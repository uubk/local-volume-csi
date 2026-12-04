// SPDX-License-Identifier: Apache-2.0

package adoption_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/adoption"
	policy "github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/adoption/adoptiontest"
)

// These are unit-level tests against a fake client -- the fast, no
// real-apiserver counterpart to reconciler_envtest_test.go. They exist
// for behaviours that either need two DIFFERENT client views (the
// uncached-read discriminator below, which envtest's shared client
// cannot express -- see envReconciler's own comment) or are awkward to
// provoke against a real apiserver (the crash-window recovery,
// which needs a LocalVolume seeded as pre-existing without ever having
// gone through this reconciler).

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}
	return scheme
}

func fakeReconciler(t *testing.T, objs ...client.Object) (*adoption.Reconciler, client.Client, *record.FakeRecorder) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objs...).Build()
	recorder := record.NewFakeRecorder(32)
	return &adoption.Reconciler{Client: c, APIReader: c, Recorder: recorder}, c, recorder
}

func mustReconcile(t *testing.T, r *adoption.Reconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
		t.Fatalf("Reconcile(%s): %v", name, err)
	}
}

// adoptableFixtureObjects returns a node, pool and LocalVolumeNode status
// that together make adoptiontest.LegacyPV() Adoptable -- the fake-client counterpart
// of reconciler_envtest_test.go's adoptionFixture. Returned as pointers
// so callers can pass them straight to fakeReconciler's variadic objs.
func adoptableFixtureObjects() (*corev1.Node, *v1alpha1.LocalVolumePool, *v1alpha1.LocalVolumeNode) {
	node := adoptiontest.OneNode()[0]
	pool := adoptiontest.BasePool()
	status := adoptiontest.ReadyStatus()[adoptiontest.TestNode]
	return &node, &pool, status
}

func TestReconcileSkipsAPVThatDidNotRequestAdoption(t *testing.T) {
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-unrequested"}}
	r, c, recorder := fakeReconciler(t, pv)

	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); !apierrors.IsNotFound(err) {
		t.Fatalf("a LocalVolume was created for a PV that never asked to be adopted: err = %v", err)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("an event was emitted for a PV that never asked to be adopted: %q", event)
	default:
	}
}

// TestReconcileSkipsAnAlreadyAdoptedPV seeds no node, pool or status at
// all -- if AlreadyAdopted did not short-circuit before Evaluate runs,
// Evaluate would refuse (this PV also carries no hostPath/local source)
// and emit an event. Asserting silence is what proves Evaluate was never
// reached, not merely that it happened to agree.
func TestReconcileSkipsAnAlreadyAdoptedPV(t *testing.T) {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pv-already-adopted",
			Annotations: map[string]string{
				policy.AnnotationAdopt:     "true",
				policy.AnnotationAdoptedAt: "2026-01-01T00:00:00Z",
			},
		},
	}
	r, c, recorder := fakeReconciler(t, pv)

	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); !apierrors.IsNotFound(err) {
		t.Fatalf("a LocalVolume was created for an already-adopted PV: err = %v", err)
	}
	select {
	case event := <-recorder.Events:
		t.Fatalf("an event was emitted for an already-adopted PV; it must never reach "+
			"Evaluate at all: %q", event)
	default:
	}
}

// TestReconcileReadsThePVThroughTheUncachedReader is the discriminator
// envtest cannot express: envReconciler (reconciler_envtest_test.go)
// necessarily gives Client and APIReader the SAME client, because
// envtest has exactly one apiserver. Here Client (the cache stand-in)
// has never seen this PV at all, and APIReader (the direct stand-in) has
// nothing else. An implementation that reads the PV via r.Client instead
// of r.APIReader gets NotFound and silently no-ops -- exactly the stale-
// informer failure the reconciler's own doc comment on Reconcile warns
// against: an adoption decision against a stale informer would create a
// CR for a PV that has since changed. (Here "stale" is total absence,
// the sharpest version of staleness a fixture can express.)
//
// The error return is deliberately ignored: with the PV absent from
// "stale", the later annotate step (which always writes through
// r.Client) has nothing to update and legitimately errors -- an artifact
// of splitting one apiserver into two independent fake trackers, not
// something a real Client/APIReader pair sharing one apiserver could
// ever hit. What is under test is only whether the CREATE happened,
// which is decided entirely by which reader supplied the PV.
func TestReconcileReadsThePVThroughTheUncachedReader(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())

	scheme := newTestScheme(t)
	stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, pool, status).Build()
	fresh := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pv).Build()

	r := &adoption.Reconciler{Client: stale, APIReader: fresh, Recorder: record.NewFakeRecorder(8)}
	_, _ = r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Name: pv.Name}})

	var volume v1alpha1.LocalVolume
	if err := stale.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); err != nil {
		t.Fatalf("no LocalVolume was created (err = %v); the PV exists only in APIReader's "+
			"view, so Reconcile must have read it through Client instead of APIReader", err)
	}
}

func TestReconcileLeavesClaimNilWhenThePVHasNoClaimRef(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())

	r, c, _ := fakeReconciler(t, node, pool, status, pv)
	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); err != nil {
		t.Fatalf("reading the LocalVolume: %v", err)
	}
	if volume.Spec.Claim != nil {
		t.Fatalf("claim = %+v, want nil; the PV carries no claimRef", volume.Spec.Claim)
	}
}

// TestReconcileLeavesClaimNilOnAPartialClaimRef pins the rule
// directly: ClaimRef carries MinLength=1 on both Namespace and Name, so
// a claimRef naming one but not the other is not representable and must
// not be faked into a claim with an empty field.
func TestReconcileLeavesClaimNilOnAPartialClaimRef(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "tenant-a"} // Name is empty

	r, c, _ := fakeReconciler(t, node, pool, status, pv)
	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); err != nil {
		t.Fatalf("reading the LocalVolume: %v", err)
	}
	if volume.Spec.Claim != nil {
		t.Fatalf("claim = %+v, want nil for a partial claimRef (namespace with no name)",
			volume.Spec.Claim)
	}
}

func TestReconcileSnapshotsTheClaimRef(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "tenant-a", Name: "data", UID: "abc-123"}

	r, c, _ := fakeReconciler(t, node, pool, status, pv)
	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); err != nil {
		t.Fatalf("reading the LocalVolume: %v", err)
	}
	want := &v1alpha1.ClaimRef{Namespace: "tenant-a", Name: "data", UID: "abc-123"}
	if volume.Spec.Claim == nil || *volume.Spec.Claim != *want {
		t.Fatalf("claim = %+v, want %+v", volume.Spec.Claim, want)
	}
}

// TestReconcileRecoversFromAPreviousCrashBetweenCreateAndAnnotate seeds
// a LocalVolume that already exists -- standing in for a previous pass
// that created the CR and crashed before reaching the annotate step.
// AlreadyExists on the Create that follows must not be
// treated as an error, and the PV must still end up annotated.
func TestReconcileRecoversFromAPreviousCrashBetweenCreateAndAnnotate(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())
	existing := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pv.Name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            adoptiontest.TestNode,
			PoolName:          adoptiontest.TestPoolName,
			Path:              adoptiontest.LegacyPath,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			Provenance:        v1alpha1.ProvenanceAdopted,
			QuotaMode:         v1alpha1.QuotaModeAccount,
		},
	}

	r, c, _ := fakeReconciler(t, node, pool, status, pv, existing)
	mustReconcile(t, r, pv.Name)

	var gotPV corev1.PersistentVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &gotPV); err != nil {
		t.Fatalf("reading the PV: %v", err)
	}
	if _, present := gotPV.Annotations[policy.AnnotationAdoptedAt]; !present {
		t.Fatalf("PV carries no %s annotation; AlreadyExists on Create must not be treated "+
			"as an error -- it is exactly a previous pass having created the CR and crashed "+
			"before annotating", policy.AnnotationAdoptedAt)
	}
}

// TestReconcileLeavesClaimNilOnAPartialClaimRefWithNameOnly is the
// reverse of TestReconcileLeavesClaimNilOnAPartialClaimRef: a claimRef
// naming Name but not Namespace is exactly as unrepresentable as the
// other way around, and claimFrom's guard checks both fields
// independently -- a fixture exercising only one side of that guard
// cannot tell an `&&` from an `||` gone wrong.
func TestReconcileLeavesClaimNilOnAPartialClaimRefWithNameOnly(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())
	pv.Spec.ClaimRef = &corev1.ObjectReference{Name: "data"} // Namespace is empty

	r, c, _ := fakeReconciler(t, node, pool, status, pv)
	mustReconcile(t, r, pv.Name)

	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &volume); err != nil {
		t.Fatalf("reading the LocalVolume: %v", err)
	}
	if volume.Spec.Claim != nil {
		t.Fatalf("claim = %+v, want nil for a partial claimRef (name with no namespace)",
			volume.Spec.Claim)
	}
}

// TestReconcileDoesNotAnnotateWhenCreateFails pins the ordering
// DIRECTLY, rather than through a fixture accident: interceptor.Funcs
// makes the LocalVolume Create fail with a genuine (non-AlreadyExists)
// error, and asserts the PV was NOT annotated as a result.
func TestReconcileDoesNotAnnotateWhenCreateFails(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())

	injected := errors.New("injected: LocalVolume create failed")
	c := fake.NewClientBuilder().WithScheme(newTestScheme(t)).
		WithObjects(node, pool, status, pv).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.LocalVolume); ok {
					return injected
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).Build()

	r := &adoption.Reconciler{Client: c, APIReader: c, Recorder: record.NewFakeRecorder(8)}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Name: pv.Name}})
	if err == nil {
		t.Fatal("Reconcile returned a nil error despite the injected Create failure")
	}

	var gotPV corev1.PersistentVolume
	if getErr := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &gotPV); getErr != nil {
		t.Fatalf("reading the PV: %v", getErr)
	}
	if _, present := gotPV.Annotations[policy.AnnotationAdoptedAt]; present {
		t.Fatalf("PV carries %s despite the LocalVolume Create failing; annotating before a "+
			"Create is confirmed to have succeeded (or already existed) leaves the PV marked "+
			"adopted with no CR behind it, which the reconciler then skips forever",
			policy.AnnotationAdoptedAt)
	}

	var lv v1alpha1.LocalVolume
	if getErr := c.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &lv); !apierrors.IsNotFound(getErr) {
		t.Fatalf("a LocalVolume exists despite the injected Create failure: err = %v", getErr)
	}
}

// requireCollisionRefusal runs one pass and asserts nothing was adopted, the refusal
// is visible on the PV, and it is retried: what clears it is another object going
// away, which reaches no watch of this reconciler.
func requireCollisionRefusal(t *testing.T, r *adoption.Reconciler, live client.Client, name string) {
	t.Helper()
	result, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		t.Fatalf("Reconcile(%s): %v", name, err)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want a positive period", result.RequeueAfter)
	}
	var volume v1alpha1.LocalVolume
	if err := live.Get(context.Background(), client.ObjectKey{Name: name}, &volume); !apierrors.IsNotFound(err) {
		t.Errorf("a LocalVolume was created over a directory another object names: err = %v", err)
	}
	select {
	case event := <-r.Recorder.(*record.FakeRecorder).Events:
		if want := "Warning " + string(policy.RefusalPathCollision) + " "; !strings.HasPrefix(event, want) {
			t.Errorf("event = %q, want prefix %q", event, want)
		}
	default:
		t.Error("no event; a refusal's only signal is the event on the PV")
	}
}

// Both PVs of a pair are refused until one of them goes, after which the other is
// adopted on its own timer.
func TestReconcileRefusesTwoPVsOverOneDirectory(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	live := requestedPV(adoptiontest.LegacyPV())
	stale := requestedPV(adoptiontest.LegacyPV())
	stale.Name = "pvc-stale"

	r, c, _ := fakeReconciler(t, node, pool, status, live, stale)
	requireCollisionRefusal(t, r, c, live.Name)
	requireCollisionRefusal(t, r, c, stale.Name)

	if err := c.Delete(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, r, live.Name)
	var volume v1alpha1.LocalVolume
	if err := c.Get(context.Background(), client.ObjectKey{Name: live.Name}, &volume); err != nil {
		t.Fatalf("the remaining PV was not adopted: %v", err)
	}
}

// The object that claimed the directory is seconds old and has reached the apiserver
// but not this process's informer.
func TestReconcileChecksForACollisionOnLiveData(t *testing.T) {
	node, pool, status := adoptableFixtureObjects()
	pv := requestedPV(adoptiontest.LegacyPV())
	claimed := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-other"},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: adoptiontest.TestNode, PoolName: adoptiontest.TestPoolName, Path: adoptiontest.LegacyPath,
		},
	}

	scheme := newTestScheme(t)
	stale := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, pool, status, pv.DeepCopy()).Build()
	fresh := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pv.DeepCopy(), claimed).Build()

	r := &adoption.Reconciler{Client: stale, APIReader: fresh, Recorder: record.NewFakeRecorder(8)}
	requireCollisionRefusal(t, r, stale, pv.Name)
}
