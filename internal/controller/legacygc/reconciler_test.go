// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	policy "github.com/uubk/local-volume-csi/internal/policy/legacygc"
)

// These are unit-level tests against a fake client -- the fast,
// no-real-apiserver counterpart to reconciler_envtest_test.go. They exist
// for behaviours that need two DIFFERENT client views (the interlock's
// uncached-read discriminator below, which envtest's shared client
// cannot express -- newReconciler() hands the same envClient to both
// Client and APIReader) or that are awkward to provoke against a real
// apiserver.

// TestReconcileInterlockSurvivesAStaleCachedRead pins C-1: the interlock's
// input (the Get for the LocalVolume named after the PV) must be read
// UNCACHED, through APIReader, exactly like the PV above it.
func TestReconcileInterlockSurvivesAStaleCachedRead(t *testing.T) {
	pv := legacyPV(releasedDeletePolicy)
	adopted := adoptedVolume()
	pool := poolWithGC(v1alpha1.LegacyGCDelete)

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}

	objs := append(clusterObjects(), pv, adopted, &pool)
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(objs...).
		Build()

	staleClient := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*v1alpha1.LocalVolume); ok {
				return apierrors.NewNotFound(
					v1alpha1.GroupVersion.WithResource("localvolumes").GroupResource(), key.Name)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	rec := record.NewFakeRecorder(8)
	r := &Reconciler{Client: staleClient, APIReader: base, Recorder: rec}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: client.ObjectKey{Name: pv.Name},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// The core data-loss check: the adopted record must survive, intact
	// and untouched. This alone does not prove the INTERLOCK is what
	// saved it, though -- see the event assertion below.
	var got v1alpha1.LocalVolume
	if err := base.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &got); err != nil {
		t.Fatalf("the adopted LocalVolume is GONE (%v): a stale cached read of the "+
			"interlock's own input let GC treat migrated production data as absent", err)
	}
	if got.Spec.LegacyCleanup {
		t.Error("the adopted LocalVolume was marked as a cleanup record despite a stale " +
			"cached interlock read")
	}
	if !got.DeletionTimestamp.IsZero() {
		t.Error("the adopted LocalVolume is being deleted despite a stale cached interlock read")
	}
	if got.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Errorf("provenance = %q, want Adopted; the adopted record was overwritten",
			got.Spec.Provenance)
	}

	// This is the discriminator, not the three checks above. Reverting
	// the interlock's Get to r.Client (staleClient) but leaving the
	// AlreadyExists handling on Create in place would ALSO leave the
	// record present, unmarked and not deleting -- the Create against
	// the real store still collides with the real adopted object and
	// still requeues rather than deleting it.
	assertEvent(t, rec, string(policy.RefusalAdopted))
}

// TestReconcileDoesNotDeleteAConcurrentlyCreatedRecord pins the other half
// of C-1: the AlreadyExists handling on Create. The uncached interlock
// read above closes the INFORMER-LAG race (adoption's Create landing
// before this reconciler's cache catches up), but it does not by itself
// make the interlock's Get and this reconciler's own Create one atomic
// operation -- two controllers in the same manager process can still
// read-then-write against the same name at the same instant.
func TestReconcileDoesNotDeleteAConcurrentlyCreatedRecord(t *testing.T) {
	pv := legacyPV(releasedDeletePolicy)
	pool := poolWithGC(v1alpha1.LegacyGCDelete)
	// Not seeded up front: the whole point is that this reconciler's own
	// interlock Get (accurate, via APIReader) finds NOTHING, because the
	// race lands AFTER that Get and before this reconciler's own Create.
	concurrent := adoptedVolume()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}

	objs := append(clusterObjects(), pv, &pool)
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.LocalVolume{}, &v1alpha1.LocalVolumeNode{}).
		WithObjects(objs...).
		Build()

	raced := false
	racingClient := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if lv, ok := obj.(*v1alpha1.LocalVolume); ok && lv.Name == pv.Name && !raced {
				raced = true
				// The concurrent writer's Create, landing first.
				if err := c.Create(ctx, concurrent); err != nil {
					t.Fatalf("seeding the concurrent write: %v", err)
				}
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	rec := record.NewFakeRecorder(8)
	r := &Reconciler{Client: racingClient, APIReader: base, Recorder: rec}

	got, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: client.ObjectKey{Name: pv.Name},
	})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got.RequeueAfter <= 0 {
		t.Error("RequeueAfter is zero after Create collided with a concurrently created " +
			"record; the next pass is what re-reads the interlock and discovers what is " +
			"really there")
	}

	var gotLV v1alpha1.LocalVolume
	if err := base.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &gotLV); err != nil {
		t.Fatalf("the concurrently created LocalVolume is GONE (%v): a real AlreadyExists "+
			"from Create was treated as license to delete whatever now holds this name", err)
	}
	if gotLV.Spec.Provenance != v1alpha1.ProvenanceAdopted || gotLV.Spec.LegacyCleanup {
		t.Errorf("the concurrently created record was overwritten or marked: "+
			"provenance=%q legacyCleanup=%v", gotLV.Spec.Provenance, gotLV.Spec.LegacyCleanup)
	}
	if !gotLV.DeletionTimestamp.IsZero() {
		t.Error("the concurrently created record is being deleted")
	}
}

// TestRecoverableSplitsRefusalsCorrectly is a direct table test over
// recoverable(), because `func recoverable(Refusal) bool { return true }`
// passes every existing test in this package, and so does one that lists
// only RefusalAdopted and RefusalPolicyRetain -- which would silently
// stop requeueing RefusalNodeIdentityUnresolved, the refusal whose
// requeue classification that recoverable() documents at length
// (recoverable()'s own doc comment). Nothing else in this package
// asserts a ZERO RequeueAfter for a permanent refusal; this does.
func TestRecoverableSplitsRefusalsCorrectly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal policy.Refusal
		want    bool
	}{
		{"Adopted", policy.RefusalAdopted, true},
		{"PolicyRetain", policy.RefusalPolicyRetain, true},
		{"PathCollision", policy.RefusalPathCollision, true},
		// Both remedies RefusalRecordVanished names -- removing
		// AnnotationCollectingAt, or deleting the PersistentVolume by
		// hand -- are writes to THIS PersistentVolume, which the For(PV)
		// watch already delivers. A timer would only poll a state that
		// cannot change without an event this reconciler already gets.
		{"RecordVanished", policy.RefusalRecordVanished, false},
		{"NoPoolsOnNode", policy.Refusal(adoption.RefusalNoPoolsOnNode), true},
		{"PoolNotServing", policy.Refusal(adoption.RefusalPoolNotServing), true},
		{"NodeIdentityUnresolved", policy.Refusal(adoption.RefusalNodeIdentityUnresolved), true},
		{"PathOutsideEveryPool", policy.Refusal(adoption.RefusalPathOutsideEveryPool), false},
		{"NotALocalVolume", policy.Refusal(adoption.RefusalNotALocalVolume), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := recoverable(tc.refusal); got != tc.want {
				t.Errorf("recoverable(%q) = %v, want %v", tc.refusal, got, tc.want)
			}
		})
	}
}

// TestAnnotationIsWrittenAfterTheRecordExists pins the ordering
// directly, and it is the ONLY test that can.
func TestAnnotationIsWrittenAfterTheRecordExists(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}

	// The canonical fixtures -- do NOT define new builders here.
	pv := legacyPV(releasedDeletePolicy)
	pool := poolWithGC(v1alpha1.LegacyGCDelete)

	objs := append([]client.Object{pv, &pool}, clusterObjects()...)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object,
				opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.LocalVolume); ok {
					return apierrors.NewInternalError(errors.New("injected: etcd is unavailable"))
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()

	r := &Reconciler{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(8)}
	_, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pv.Name},
	})
	if err == nil {
		t.Fatal("Reconcile swallowed a failed record Create; it must surface it so the " +
			"work is retried rather than silently skipped")
	}

	var got corev1.PersistentVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &got); err != nil {
		t.Fatalf("reading the PV back: %v", err)
	}
	if policy.Collecting(&got) {
		t.Fatal("PV marked collecting without a cleanup record; the next pass would refuse it as RecordVanished")
	}
}
