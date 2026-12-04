// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/legacygc"
)

// retarget takes one of the canonical LocalVolume fixtures and points
// it at this test's own objects, WITHOUT touching any other field.
func retarget(v *v1alpha1.LocalVolume, name, nodeID, poolName, path string) *v1alpha1.LocalVolume {
	out := v.DeepCopy()
	out.Name = name
	out.Spec.NodeID = nodeID
	out.Spec.PoolName = poolName
	out.Spec.Path = path
	return out
}

// envFixture creates the Node, LocalVolumePool, LocalVolumeNode and
// PersistentVolume that a collectable legacy volume needs, and returns
// the PV's name. suffix keeps names unique: envtest cases share ONE
// apiserver, so every object here is visible to every other test in the
// package and isolation rests on names and selectors being disjoint.
func envFixture(t *testing.T, suffix string, gcPolicy v1alpha1.LegacyGCPolicy) string {
	t.Helper()

	nodeName := "node-" + suffix
	poolName := "pool-" + suffix
	poolPath := "/var/lib/lvtest-" + suffix
	pvName := "pvc-" + suffix

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   nodeName,
		Labels: map[string]string{"kubernetes.io/hostname": nodeName, "pool": poolName},
	}}
	mustCreate(t, node)

	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:           poolPath,
			NodeSelector:   map[string]string{"pool": poolName},
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 1000, End: 2000},
			LegacyGCPolicy: gcPolicy,
		},
	}
	mustCreate(t, pool)

	// The node must publish Ready AND list this pool, or
	// adoption.Evaluate refuses with RefusalPoolNotServing and every
	// case below collapses to the same refusal -- passing for the wrong
	// reason. Status is a subresource: Create does not carry it.
	lvn := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	mustCreate(t, lvn)
	lvn.Status = v1alpha1.LocalVolumeNodeStatus{
		// BOTH fields. PoolStatus.Path has no omitempty, and
		// adoptiontest.ReadyStatus sets both --
		// match it rather than inventing a narrower one.
		Pools: []v1alpha1.PoolStatus{{Name: poolName, Path: poolPath}},
		Conditions: []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "Serving",
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: lvn.Generation,
		}},
	}
	if err := envClient.Status().Update(envtestCtx, lvn); err != nil {
		t.Fatalf("publishing LocalVolumeNode status: %v", err)
	}

	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        pvName,
			Annotations: map[string]string{policy.AnnotationProvisionedBy: policy.ProvisionerLocalPath},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			// Delete, not Retain: the runbook tells operators to patch
			// Retain onto volumes they intend to ADOPT, and Ours()
			// deliberately excludes those.
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				// Upstream's real shape: hostPath, and a directory named
				// <pv>_<ns>_<pvc> rather than after the PV.
				HostPath: &corev1.HostPathVolumeSource{
					Path: poolPath + "/" + pvName + "_default_claim",
				},
			},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "kubernetes.io/hostname",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{nodeName},
					}},
				}},
			}},
		},
	}
	mustCreate(t, pv)

	// PHASE IS A STATUS SUBRESOURCE AND A Create CARRYING IT IS SILENTLY
	// DROPPED. Without this the PV reads Pending, Ours() returns false,
	// and EVERY case in this file gets DispositionIgnore and passes for
	// entirely the wrong reason.
	pv.Status.Phase = corev1.VolumeReleased
	if err := envClient.Status().Update(envtestCtx, pv); err != nil {
		t.Fatalf("setting the PV phase to Released: %v", err)
	}

	return pvName
}

// clearPVProtection simulates the ONE controller envtest does not run
// that the proof depends on. A real apiserver's
// StorageObjectInUseProtection admission plugin stamps
// kubernetes.io/pv-protection onto every PersistentVolume at creation
// (internal/controller/adoption/reconciler_envtest_test.go's createPV hits the same
// thing), and only the PV-protection CONTROLLER ever removes it -- which
// it does as soon as it observes the PV is not Bound, well before this
// package's own Delete would otherwise be the last word.
func clearPVProtection(t *testing.T, name string) {
	t.Helper()
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		t.Fatalf("reading PersistentVolume %s to clear pv-protection: %v", name, err)
	}
	if !controllerutil.ContainsFinalizer(&pv, "kubernetes.io/pv-protection") {
		return
	}
	controllerutil.RemoveFinalizer(&pv, "kubernetes.io/pv-protection")
	if err := envClient.Update(envtestCtx, &pv); err != nil {
		t.Fatalf("clearing pv-protection on PersistentVolume %s: %v", name, err)
	}
}

// releaseRecord plays the node agent's release() on a cleanup record:
// Writes status.releasedAt through the subresource and
// leaves the finalizer for the controller to clear after deleting the PV.
func releaseRecord(t *testing.T, name string) {
	t.Helper()
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &rec); err != nil {
		t.Fatalf("reading the cleanup record: %v", err)
	}
	now := metav1.Now()
	rec.Status.ReleasedAt = &now
	rec.Status.Phase = v1alpha1.VolumePhaseReleasing
	if err := envClient.Status().Update(envtestCtx, &rec); err != nil {
		t.Fatalf("writing releasedAt: %v", err)
	}
}

// requirePVAlive asserts the named PersistentVolume was NOT deleted, and
// returns it so the caller can layer further assertions (Collecting(),
// annotations,...) on top.
func requirePVAlive(t *testing.T, name string) *corev1.PersistentVolume {
	t.Helper()
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("PersistentVolume %s is gone (%v), but it must survive here", name, err)
	}
	if !pv.DeletionTimestamp.IsZero() {
		t.Fatalf("PersistentVolume %s has a deletionTimestamp: Reconcile issued a Delete "+
			"against it even though Get still returns the object (pv-protection masks "+
			"this on a real apiserver -- see clearPVProtection's comment)", name)
	}
	return &pv
}

func mustCreate(t *testing.T, obj client.Object) {
	t.Helper()
	if err := envClient.Create(envtestCtx, obj); err != nil {
		t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, obj) })
}

// newReconciler builds one against the envtest client with a recording
// event sink, so refusal events are assertable.
func newReconciler() (*Reconciler, *record.FakeRecorder) {
	rec := record.NewFakeRecorder(32)
	return &Reconciler{
		Client:    envClient,
		APIReader: envClient,
		Recorder:  rec,
	}, rec
}

// assertEvent drains the fake recorder and requires one event whose text
// contains reason. Non-blocking: FakeRecorder's channel is buffered, and
// a bare range over it would block forever once drained.
func assertEvent(t *testing.T, rec *record.FakeRecorder, reason string) {
	t.Helper()
	for {
		select {
		case ev := <-rec.Events:
			if strings.Contains(ev, reason) {
				return
			}
		default:
			t.Errorf("no event mentioning %q was recorded; an operator inspecting this PV "+
				"with `kubectl describe pv` would see nothing explaining the refusal", reason)
			return
		}
	}
}

// TestReconcileCreatesACleanupRecordCarryingTheFinalizer is the ordering
// guarantee, and the finalizer assertion is the load-bearing half.
func TestReconcileCreatesACleanupRecordCarryingTheFinalizer(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "finalizer", v1alpha1.LegacyGCDelete)

	r, _ := newReconciler()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pvName},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// The reconcile creates the record AND deletes it. Nothing clears the
	// finalizer here -- there is no node agent in envtest -- so a correct
	// implementation leaves the object present and terminating.
	var got v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &got); err != nil {
		t.Fatalf("the cleanup record is GONE immediately after reconcile (%v). It was "+
			"created without a finalizer, so the delete that follows removed it before any "+
			"node agent could act -- release() returns early on a missing finalizer, so the "+
			"legacy directory is leaked and the PV deletion that follows removes the only "+
			"object naming it", err)
	}
	if !controllerutil.ContainsFinalizer(&got, "localvolume.k8s.maxf.dev/node-cleanup") {
		t.Error("the cleanup record carries no node-cleanup finalizer")
	}
	if got.DeletionTimestamp.IsZero() {
		t.Error("the cleanup record was created but never deleted; nothing will run the " +
			"release path that actually removes the directory")
	}
	if !got.Spec.LegacyCleanup {
		t.Error("spec.legacyCleanup is false; the node agent will PROVISION this record " +
			"rather than leaving it inert")
	}
	if got.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Errorf("quotaMode = %q, want Account: if the agent's legacyCleanup branch were "+
			"ever bypassed, Enforce would apply a real bhard to live legacy data",
			got.Spec.QuotaMode)
	}
	// This assertion alone cannot fail from an implementation that simply
	// omits spec.provenance: api/v1alpha1/localvolume_types.go defaults it
	// to Native (+kubebuilder:default=Native), so an omitted field reads
	// back exactly what this checks for. Kept anyway -- it still catches
	// an implementation that explicitly sets Adopted -- but the quotaMode
	// check immediately above is the one that is load-bearing here:
	// quotaMode defaults to Enforce, not Account, so THAT field being
	// silently omitted would apply a real bhard to live legacy data and
	// this test would catch it where this one cannot.
	if got.Spec.Provenance != v1alpha1.ProvenanceNative {
		t.Errorf("provenance = %q, want Native: Adopted would make a bypassed branch WALK "+
			"and stamp the tree, which takes ~17 minutes for a million entries",
			got.Spec.Provenance)
	}
}

// TestReconcileRefusesAPVWithAnAdoptedLocalVolume is THE interlock at the
// apiserver, not just in Evaluate. Its failure mode is deleting the
// directory an adopted LocalVolume is accounting for: silent data loss on
// exactly the volumes carrying migrated production data.
func TestReconcileRefusesAPVWithAnAdoptedLocalVolume(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "interlock", v1alpha1.LegacyGCDelete)

	// The canonical adopted fixture, retargeted at this test's own
	// objects. NOT rebuilt inline: everything that matters here --
	// Provenance Adopted, LegacyCleanup explicitly false -- comes from the
	// one place that defines what an adopted volume looks like, so this
	// test and the pure decision tests cannot drift apart.
	adopted := retarget(adoptedVolume(), pvName, "node-interlock", "pool-interlock",
		"/var/lib/lvtest-interlock/"+pvName+"_default_claim")
	mustCreate(t, adopted)

	r, rec := newReconciler()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pvName},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var got v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &got); err != nil {
		t.Fatalf("the adopted LocalVolume is GONE after reconcile (%v). The interlock did "+
			"not hold and this is the data-loss path: its directory holds migrated "+
			"production data", err)
	}
	if got.Spec.LegacyCleanup {
		t.Error("the adopted LocalVolume was MARKED as a cleanup record. Deleting it now " +
			"runs Teardown on a tenant's migrated data")
	}
	if !got.DeletionTimestamp.IsZero() {
		t.Error("the adopted LocalVolume is being DELETED, which runs the node's release " +
			"path against the tenant's directory")
	}
	if got.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Errorf("provenance = %q, want Adopted; the adopted record was overwritten",
			got.Spec.Provenance)
	}

	// The PV must survive AND must NOT be annotated as collecting: that
	// annotation is what the finish path reads as "cleanup finished, delete the
	// PV", so writing it here would arm a delayed deletion of a live
	// volume's PV. requirePVAlive covers both the Get and the
	// deletionTimestamp check -- see its comment for why the plain Get
	// this replaced was not sufficient on its own.
	pv := requirePVAlive(t, pvName)
	if policy.Collecting(pv) {
		t.Error("refused PV marked collecting: without a cleanup record the reconciler would delete it")
	}

	assertEvent(t, rec, string(policy.RefusalAdopted))
}

// TestReconcileCollectsNothingUnderRetainPolicy sets legacyGCPolicy
// EXPLICITLY to Retain, while its sibling sets it explicitly to Delete, so
// the two fixtures differ in one FIELD VALUE rather than in whether the
// field is present at all. That is deliberate -- a fixture that omitted it
// would differ in two ways, which envFixture's own comment forbids.
func TestReconcileCollectsNothingUnderRetainPolicy(t *testing.T) {
	requireEnvtest(t)
	// Identical to the sibling above in EVERY field but this one.
	pvName := envFixture(t, "retainpolicy", v1alpha1.LegacyGCRetain)

	r, rec := newReconciler()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pvName},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var got v1alpha1.LocalVolume
	err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &got)
	if err == nil {
		t.Fatal("a cleanup record was created for a pool at legacyGCPolicy: Retain. A fresh " +
			"install would begin deleting data the moment it was deployed")
	}
	if !apierrors.IsNotFound(err) {
		t.Fatalf("unexpected error reading the record back: %v", err)
	}

	// requirePVAlive, not a bare Get: a bare Get succeeding is not proof
	// Retain was honoured. Reconcile issuing Delete against this PV would
	// only set deletionTimestamp on a real apiserver -- pv-protection
	// (see requirePVAlive's comment) keeps Get returning it regardless --
	// so this is the one check in the package that actually stands
	// between "Retain is opt-in" and a fresh install deleting
	// data the moment it is deployed.
	pv := requirePVAlive(t, pvName)
	if policy.Collecting(pv) {
		t.Error("PV marked collecting under Retain, allowing deletion on a later pass")
	}

	// Notify(RefusalPolicyRetain) is false ON PURPOSE: this is the shipped
	// default, and eventing it would put a Warning on every legacy PV in
	// every cluster that installed this driver without opting in.
	select {
	case ev := <-rec.Events:
		t.Errorf("an event was emitted for the DEFAULT configuration: %q", ev)
	default:
	}
}

// TestReconcileRequeuesRefusalsWhoseRemedyIsElsewhere asserts a NON-ZERO
// RequeueAfter for RefusalAdopted and RefusalPolicyRetain.
func TestReconcileRequeuesRefusalsWhoseRemedyIsElsewhere(t *testing.T) {
	requireEnvtest(t)

	t.Run("PolicyRetain, whose remedy is patching a LocalVolumePool", func(t *testing.T) {
		pvName := envFixture(t, "requeue-policy", v1alpha1.LegacyGCRetain)
		r, _ := newReconciler()
		got, err := r.Reconcile(envtestCtx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: pvName},
		})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if got.RequeueAfter <= 0 {
			t.Error("RequeueAfter is zero. The remedy is patching a LocalVolumePool, and " +
				"SetupWithManager watches PersistentVolume only -- so an operator who " +
				"sets legacyGCPolicy: Delete waits on controller-runtime's TEN-HOUR " +
				"default resync. That exact shape shipped once already and the live e2e " +
				"measured the operator running the printed remedy and nothing happening")
		}
	})

	t.Run("Adopted, whose remedy is deleting a LocalVolume", func(t *testing.T) {
		pvName := envFixture(t, "requeue-adopted", v1alpha1.LegacyGCDelete)
		mustCreate(t, retarget(adoptedVolume(), pvName, "node-requeue-adopted",
			"pool-requeue-adopted",
			"/var/lib/lvtest-requeue-adopted/"+pvName+"_default_claim"))
		r, _ := newReconciler()
		got, err := r.Reconcile(envtestCtx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: pvName},
		})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if got.RequeueAfter <= 0 {
			t.Error("RequeueAfter is zero; the remedy is deleting a LocalVolume, which " +
				"this reconciler does not watch")
		}
	})
}

// Delete the PV only after the node reports the directory gone, then remove
// the cleanup record's finalizer.
func TestReconcileDeletesThePVOnceTheRecordReportsReleasedThenRemovesItsFinalizer(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "sequence", v1alpha1.LegacyGCDelete)
	r, _ := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}

	// Pass 1: record created (and deleted), PV annotated, PV STILL THERE.
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	pv := requirePVAlive(t, pvName)
	if !policy.Collecting(pv) {
		t.Fatal("the PV was not annotated")
	}

	// Pass 2: record present, terminating, NOT released -- no node agent
	// here. The PV must still survive.
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 2: %v", err)
	}
	requirePVAlive(t, pvName)

	// The node reports: releasedAt, finalizer kept.
	releaseRecord(t, pvName)

	// Pass 3: finish -- PV deleted, THEN the finalizer removed.
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 3: %v", err)
	}
	clearPVProtection(t, pvName)
	var gone corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &gone); err == nil {
		t.Error("the PV survived after its cleanup record reported released")
	} else if !apierrors.IsNotFound(err) {
		t.Errorf("unexpected error: %v", err)
	}
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); !apierrors.IsNotFound(err) {
		t.Errorf("the cleanup record still exists (finalizers %v, err %v); GC removes the "+
			"finalizer after the PV", rec.Finalizers, err)
	}
}

// A hand-cleared finalizer can leave data on disk. Keep the annotated PV
// until the operator removes its annotation to retry collection.
func TestAnAnnotatedPVWithNoRecordIsRefusedAsRecordVanished(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "vanished", v1alpha1.LegacyGCDelete)

	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &pv); err != nil {
		t.Fatalf("reading the PV: %v", err)
	}
	pv.Annotations[policy.AnnotationCollectingAt] = time.Now().UTC().Format(time.RFC3339)
	if err := envClient.Update(envtestCtx, &pv); err != nil {
		t.Fatalf("annotating: %v", err)
	}

	r, rec := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}
	result, err := r.Reconcile(envtestCtx, req)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	requirePVAlive(t, pvName)
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v; both remedies are PV writes the watch sees", result.RequeueAfter)
	}
	assertEvent(t, rec, string(policy.RefusalRecordVanished))

	// The remedy: remove the annotation -> GC starts over.
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &pv); err != nil {
		t.Fatal(err)
	}
	delete(pv.Annotations, policy.AnnotationCollectingAt)
	if err := envClient.Update(envtestCtx, &pv); err != nil {
		t.Fatalf("removing the annotation: %v", err)
	}
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile after the remedy: %v", err)
	}
	var fresh v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &fresh); err != nil {
		t.Fatalf("no fresh cleanup record after removing the annotation (%v); the remedy the "+
			"refusal names does not work", err)
	}
	requirePVAlive(t, pvName)
}

// TestAReleasedRecordWhosePVIsAlreadyGoneHasItsFinalizerRemoved: GC
// crashed between the PV delete and the finalizer removal, or an admin
// deleted the PV by hand. The PV-keyed reconcile finds no PV and must
// still finish the record.
func TestAReleasedRecordWhosePVIsAlreadyGoneHasItsFinalizerRemoved(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "pvgone", v1alpha1.LegacyGCDelete)
	r, _ := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	releaseRecord(t, pvName)

	// The PV goes first, by hand.
	clearPVProtection(t, pvName)
	if err := envClient.Delete(envtestCtx, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("deleting the PV: %v", err)
	}

	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile with the PV absent: %v", err)
	}
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); !apierrors.IsNotFound(err) {
		t.Fatalf("the released record still exists with finalizers %v (err %v)", rec.Finalizers, err)
	}
}

// TestAReleasedRecordOnAPVFlippedToRetainReleasesTheRecordAndKeepsThePV:
// the operator said keep the data mid-collection. The record's job is
// done and its finalizer must come off; the PV is left alone with its
// annotation.
func TestAReleasedRecordOnAPVFlippedToRetainReleasesTheRecordAndKeepsThePV(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "retainflip", v1alpha1.LegacyGCDelete)
	r, _ := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}
	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	releaseRecord(t, pvName)

	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &pv); err != nil {
		t.Fatal(err)
	}
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
	if err := envClient.Update(envtestCtx, &pv); err != nil {
		t.Fatalf("flipping to Retain: %v", err)
	}

	if _, err := r.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	requirePVAlive(t, pvName)
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); !apierrors.IsNotFound(err) {
		t.Fatalf("the released record still exists (finalizers %v, err %v); the Released check "+
			"must run BEFORE the Ours gate", rec.Finalizers, err)
	}
}

// finalizerRemovalFails is envClient with the ONE write that removes a
// LocalVolume's finalizer made to fail. On a healthy apiserver "PV
// first, finalizer second" and the reverse leave identical end states,
// so a finalizer failure makes the ordering observable.
type finalizerRemovalFails struct{ client.Client }

func (f finalizerRemovalFails) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if lv, ok := obj.(*v1alpha1.LocalVolume); ok && !controllerutil.ContainsFinalizer(lv, finalizerNodeCleanup) {
		return errors.New("injected: finalizer removal failed")
	}
	return f.Client.Update(ctx, obj, opts...)
}

// pvDeleteFails is the mirror image.
type pvDeleteFails struct{ client.Client }

func (f pvDeleteFails) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.PersistentVolume); ok {
		return errors.New("injected: PV delete failed")
	}
	return f.Client.Delete(ctx, obj, opts...)
}

func TestFinishDeletesThePVBeforeRemovingTheFinalizer(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "order", v1alpha1.LegacyGCDelete)
	setup, _ := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}
	if _, err := setup.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	releaseRecord(t, pvName)

	// Finalizer removal fails: the PV must ALREADY be deleted.
	r := &Reconciler{Client: finalizerRemovalFails{envClient}, APIReader: envClient, Recorder: record.NewFakeRecorder(16)}
	if _, err := r.Reconcile(envtestCtx, req); err == nil {
		t.Fatal("expected the injected failure to surface")
	}
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &pv); err != nil {
		t.Fatalf("reading the PV: %v", err)
	}
	if pv.DeletionTimestamp.IsZero() {
		t.Fatal("the PV was not deleted before the finalizer removal was attempted; a crash " +
			"between the two must leave 'record present with the signal', never 'record gone, " +
			"PV present'")
	}
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); err != nil || !controllerutil.ContainsFinalizer(&rec, finalizerNodeCleanup) {
		t.Fatalf("record finalizers %v (err %v); the record must survive the failed removal", rec.Finalizers, err)
	}
}

func TestFinishDoesNotRemoveTheFinalizerIfThePVDeleteFails(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "order2", v1alpha1.LegacyGCDelete)
	setup, _ := newReconciler()
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: pvName}}
	if _, err := setup.Reconcile(envtestCtx, req); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	releaseRecord(t, pvName)

	r := &Reconciler{Client: pvDeleteFails{envClient}, APIReader: envClient, Recorder: record.NewFakeRecorder(16)}
	if _, err := r.Reconcile(envtestCtx, req); err == nil {
		t.Fatal("expected the injected failure to surface")
	}
	requirePVAlive(t, pvName)
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); err != nil || !controllerutil.ContainsFinalizer(&rec, finalizerNodeCleanup) {
		t.Fatalf("record finalizers %v (err %v); the finalizer came off before the PV was deleted", rec.Finalizers, err)
	}
}

// TestAnUNannotatedPVWithNoRecordIsSTARTED, not finished. This is the
// discriminating pair to the test above, and the one that catches an
// implementation reading "no record" alone as completion -- which would
// delete every stranded legacy PV in the cluster on the first reconcile
// without cleaning a single directory.
func TestAnUNannotatedPVWithNoRecordIsSTARTED(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "started", v1alpha1.LegacyGCDelete)

	r, _ := newReconciler()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pvName},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// A cleanup record must EXIST (terminating). If the finish gate read
	// "no record" alone as completion, this fresh PV -- which nothing has
	// ever touched -- would be deleted on its first reconcile with its
	// directory untouched.
	var rec v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec); err != nil {
		t.Fatalf("no cleanup record was created for a never-collected PV (%v); the finish "+
			"gate is reading an absent record as 'done'", err)
	}
	// requirePVAlive, not a bare Get: a plain error check here cannot
	// distinguish "never touched" from "Delete issued and stuck behind
	// pv-protection" -- see its comment.
	requirePVAlive(t, pvName)
}

// startManager runs THIS package's reconciler under a real manager, so
// SetupWithManager's watches -- not a direct Reconcile call -- are what
// drives work. SkipNameValidation because controller-runtime's
// controller names are unique per PROCESS and this package's envtest
// binary may start more than one manager over its lifetime, a disabled
// metrics listener so two managers cannot fight over a port, and NO
// SyncPeriod, which leaves controller-runtime's TEN-HOUR default in
// place -- so nothing inside a 20s window can drive a reconcile except
// a watch event.
func startManager(t *testing.T) {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:         envScheme,
		LeaderElection: false,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Controller:     config.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}
	r := &Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("legacygc-test"),
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(envtestCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mgr.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

// waitFor polls check until it holds or 20s elapse.
func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestTheLocalVolumeWatchFinishesAReleasedRecordWhosePVIsGone is the
// LocalVolume watch as a non-degradation test, and it is the only
// executed evidence that SetupWithManager's second watch is wired at
// all.
func TestTheLocalVolumeWatchFinishesAReleasedRecordWhosePVIsGone(t *testing.T) {
	requireEnvtest(t)
	pvName := envFixture(t, "watch", v1alpha1.LegacyGCDelete)

	// One direct pass, before any manager exists: record created (and
	// deleted, so it is terminating behind its finalizer) and the PV
	// annotated.
	r, _ := newReconciler()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: pvName},
	}); err != nil {
		t.Fatalf("reconcile 1: %v", err)
	}
	releaseRecord(t, pvName)

	// The PV goes by hand, and its absence is asserted rather than
	// assumed: if pv-protection still held it, the For(PV) watch would
	// have an object to fire on and this test could pass without the
	// LocalVolume watch existing at all.
	clearPVProtection(t, pvName)
	if err := envClient.Delete(envtestCtx, &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvName},
	}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("deleting the PV: %v", err)
	}
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &pv); !apierrors.IsNotFound(err) {
		t.Fatalf("the PersistentVolume is still there (err %v); this test's premise is that "+
			"the For(PersistentVolume) watch has nothing to fire on", err)
	}

	// Only now: the record is the sole object left, and only a
	// LocalVolume event can enqueue it.
	startManager(t)
	waitFor(t, "the LocalVolume watch to enqueue the released record and GC to finish it", func() bool {
		var rec v1alpha1.LocalVolume
		return apierrors.IsNotFound(envClient.Get(envtestCtx, client.ObjectKey{Name: pvName}, &rec))
	})
}
