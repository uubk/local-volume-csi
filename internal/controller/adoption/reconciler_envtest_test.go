// SPDX-License-Identifier: Apache-2.0

package adoption_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/adoption"
	policy "github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/adoption/adoptiontest"
)

// envReconciler builds a Reconciler against the real apiserver. Both
// Client and APIReader point at the same envtest client -- proving the
// two genuinely diverge (Reconcile must read the PV through APIReader,
// not Client) is reconciler_test.go's job, with a fake-client pair built
// specifically to disagree; that discriminator does not need a real
// apiserver.
func envReconciler(t *testing.T) (*adoption.Reconciler, *record.FakeRecorder) {
	t.Helper()
	recorder := record.NewFakeRecorder(32)
	return &adoption.Reconciler{
		Client:    envClient,
		APIReader: envClient,
		Recorder:  recorder,
	}, recorder
}

func reconcileAdoption(t *testing.T, r *adoption.Reconciler, name string) reconcile.Result {
	t.Helper()
	// A LocalVolume this call creates carries no finalizer of its own
	// and is cluster-scoped like the PV, but unlike
	// the PV fixture helpers below, nothing else in this file cleans one
	// up. Every envtest fixture in this file that creates a PV also
	// reuses the SAME fixed name (adoptiontest.LegacyPV()'s), and without this the
	// LocalVolume from one test's successful Create outlives that test
	// and is found by client.Get in every later test reconciling the
	// same name -- Create then silently hits AlreadyExists and the
	// leftover, wrong-fixture object is never replaced.
	t.Cleanup(func() {
		_ = envClient.Delete(envtestCtx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
	})
	result, err := r.Reconcile(envtestCtx, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		t.Fatalf("Reconcile(%s): %v", name, err)
	}
	return result
}

func createNode(t *testing.T, name string, labels map[string]string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	if err := envClient.Create(envtestCtx, node); err != nil {
		t.Fatalf("creating node %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, node) })
	return node
}

// createPool defaults projectIDRange when the fixture left it at its
// zero value -- the CRD requires a non-zero one and callers that don't
// care which IDs get allocated (every test in this file; adoption never
// allocates a project ID itself) should not have to spell one out.
func createPool(t *testing.T, pool v1alpha1.LocalVolumePool) *v1alpha1.LocalVolumePool {
	t.Helper()
	if pool.Spec.ProjectIDRange == (v1alpha1.ProjectIDRange{}) {
		pool.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 70000, End: 79999}
	}
	if err := envClient.Create(envtestCtx, &pool); err != nil {
		t.Fatalf("creating pool %s: %v", pool.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &pool) })
	return &pool
}

// createNodeStatus creates a LocalVolumeNode bare and then writes status
// through the status subresource -- a plain Create does NOT persist
// status against a real apiserver, unlike the fake client.
func createNodeStatus(t *testing.T, status v1alpha1.LocalVolumeNode) {
	t.Helper()
	bare := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: status.Name}}
	if err := envClient.Create(envtestCtx, bare); err != nil {
		t.Fatalf("creating LocalVolumeNode %s: %v", status.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, bare) })
	bare.Status = status.Status
	// adoptiontest.ReadyStatus() builds its Condition by
	// hand for the pure Evaluate() function, which never looks at
	// LastTransitionTime and so never needed one set. The CRD schema
	// disagrees: metav1.Condition marks it required.
	for i := range bare.Status.Conditions {
		if bare.Status.Conditions[i].LastTransitionTime.IsZero() {
			bare.Status.Conditions[i].LastTransitionTime = metav1.Now()
		}
	}
	if err := envClient.Status().Update(envtestCtx, bare); err != nil {
		t.Fatalf("writing status for LocalVolumeNode %s: %v", status.Name, err)
	}
}

// createPV defaults spec.accessModes when the fixture left it unset --
// adoptiontest's PV fixtures build only what Evaluate itself reads
// (capacity, nodeAffinity, hostPath/local), and Evaluate never consults
// accessModes. The real apiserver requires it regardless.
func createPV(t *testing.T, pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	t.Helper()
	if len(pv.Spec.AccessModes) == 0 {
		pv.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	if err := envClient.Create(envtestCtx, pv); err != nil {
		t.Fatalf("creating PersistentVolume %s: %v", pv.Name, err)
	}
	t.Cleanup(func() {
		var current corev1.PersistentVolume
		if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pv.Name}, &current); err != nil {
			return
		}
		if len(current.Finalizers) > 0 {
			current.Finalizers = nil
			_ = envClient.Update(envtestCtx, &current)
		}
		_ = envClient.Delete(envtestCtx, &current)
	})
	return pv
}

// requestedPV sets the adopt annotation. Evaluate itself never consults
// it (that is policy.Requested's and the reconciler's job, deliberately
// kept separate), so every fixture below that
// wants Reconcile to actually run adoption adds it explicitly.
func requestedPV(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[policy.AnnotationAdopt] = "true"
	return pv
}

func getLocalVolume(t *testing.T, name string) (*v1alpha1.LocalVolume, bool) {
	t.Helper()
	var volume v1alpha1.LocalVolume
	switch err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); {
	case apierrors.IsNotFound(err):
		return nil, false
	case err != nil:
		t.Fatalf("reading LocalVolume %s: %v", name, err)
	}
	return &volume, true
}

func getPV(t *testing.T, name string) *corev1.PersistentVolume {
	t.Helper()
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("reading PersistentVolume %s: %v", name, err)
	}
	return &pv
}

// adoptionFixture creates a node, a pool rooted at adoptiontest.TestPoolPath, and a
// Ready LocalVolumeNode status naming that pool -- the minimum an
// Adoptable verdict requires (adoptiontest's OneNode/BasePool/
// ReadyStatus shape, reused here against a real apiserver). mutatePool
// lets a caller override the pool afterward -- the discriminating
// fixture sets DefaultQuotaMode: Enforce this way.
func adoptionFixture(t *testing.T, mutatePool ...func(*v1alpha1.LocalVolumePool)) {
	t.Helper()
	createNode(t, adoptiontest.TestNode, map[string]string{"kubernetes.io/hostname": adoptiontest.TestNode})

	pool := adoptiontest.BasePool()
	for _, m := range mutatePool {
		m(&pool)
	}
	createPool(t, pool)

	createNodeStatus(t, *adoptiontest.ReadyStatus()[adoptiontest.TestNode])
}

// TestAdoptionNamesTheCRAfterThePV pins the invariant.
//
// The name is asserted against the PV's own name rather than a literal,
// so a fixture rename cannot make this pass vacuously.
func TestAdoptionNamesTheCRAfterThePV(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q; the CR must be named after the PV", pv.Name)
	}
	if volume.Name != pv.Name {
		t.Fatalf("LocalVolume name = %q, want the PV's own name %q", volume.Name, pv.Name)
	}
}

// An Enforce pool default distinguishes adoption's Account mode from inheritance.
func TestAdoptionRefusesToEnforceEvenWhenThePoolDefaultsToEnforce(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t, func(pool *v1alpha1.LocalVolumePool) {
		pool.Spec.DefaultQuotaMode = v1alpha1.QuotaModeEnforce
	})

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q; adoption did not run", pv.Name)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Fatalf("quotaMode = %q, want %q even though the pool's own defaultQuotaMode is "+
			"Enforce -- an adopted volume must never inherit it",
			volume.Spec.QuotaMode, v1alpha1.QuotaModeAccount)
	}
}

// TestAdoptionCopiesThePathVerbatim uses upstream's REAL directory shape,
// <pv>_<ns>_<pvc>, measured from local-path-provisioner v0.0.31. A
// fixture at poolRoot/<pvName> would pass for an implementation that
// reconstructs the path from the pool root and the CR name, which is
// exactly the bug.
func TestAdoptionCopiesThePathVerbatim(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q; adoption did not run", pv.Name)
	}
	if volume.Spec.Path != adoptiontest.LegacyPath {
		t.Fatalf("path = %q, want %q verbatim; the source is spec.hostPath.path and it must "+
			"be copied as-is", volume.Spec.Path, adoptiontest.LegacyPath)
	}

	// The fixture is discriminating only if this does NOT hold: a
	// reconstructed poolRoot/<pvName> path must differ from the real
	// upstream shape, or an implementation with exactly the bug this test
	// exists to catch would still pass.
	reconstructed := filepath.Join(adoptiontest.TestPoolPath, pv.Name)
	if volume.Spec.Path == reconstructed {
		t.Fatalf("path %q coincides with the reconstructed poolRoot/<pvName> shape %q; this "+
			"fixture no longer discriminates against the reconstructed-path bug", volume.Spec.Path, reconstructed)
	}
}

// TestAdoptionIsIdempotent runs the reconciler twice and asserts one CR
// and one adopted-at annotation, with the annotation's VALUE unchanged
// between passes -- a re-stamped timestamp would mean the second pass
// re-adopted.
func TestAdoptionIsIdempotent(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)

	reconcileAdoption(t, r, pv.Name)
	firstVolume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q after the first pass", pv.Name)
	}
	firstStamp, present := getPV(t, pv.Name).Annotations[policy.AnnotationAdoptedAt]
	if !present {
		t.Fatalf("PV %s carries no %s annotation after the first pass", pv.Name, policy.AnnotationAdoptedAt)
	}

	reconcileAdoption(t, r, pv.Name)

	secondVolume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("LocalVolume %q is gone after the second pass", pv.Name)
	}
	if secondVolume.ResourceVersion != firstVolume.ResourceVersion {
		t.Fatalf("LocalVolume resourceVersion changed from %q to %q; a second reconcile of an "+
			"already-adopted PV must not touch the CR at all", firstVolume.ResourceVersion,
			secondVolume.ResourceVersion)
	}

	secondStamp := getPV(t, pv.Name).Annotations[policy.AnnotationAdoptedAt]
	if secondStamp != firstStamp {
		t.Fatalf("adopted-at changed from %q to %q; a re-stamped timestamp means the second "+
			"pass re-adopted", firstStamp, secondStamp)
	}
}

// TestAdoptionDoesNotReadoptAnAnnotatedPVWhoseCRWasDeleted is the
// safety property. Deleting a LocalVolume runs the node-cleanup finalizer
// and removes the DIRECTORY, so recreating the CR would hand an empty
// directory back to a still-Bound PV.
func TestAdoptionDoesNotReadoptAnAnnotatedPVWhoseCRWasDeleted(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q after the first pass", pv.Name)
	}
	if len(volume.Finalizers) != 0 {
		t.Fatalf("LocalVolume carries finalizers %v; the adoption reconciler adds none of its "+
			"own -- if this ever fires it means the node agent's "+
			"node-cleanup finalizer somehow attached here and this test's own Delete below "+
			"would hang", volume.Finalizers)
	}
	if err := envClient.Delete(envtestCtx, volume); err != nil {
		t.Fatalf("deleting the LocalVolume: %v", err)
	}
	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("LocalVolume %q still exists right after Delete; this test simulates the CR "+
			"being gone entirely, and cannot proceed if it is not", pv.Name)
	}

	reconcileAdoption(t, r, pv.Name)

	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("LocalVolume %q was recreated; the PV's adopted-at annotation must stop "+
			"re-adoption even once the CR is gone -- an automatic re-adopt would hand an "+
			"empty directory back to a still-Bound PV", pv.Name)
	}
}

// TestAdoptionEmitsAnEventNamingEveryPoolConsidered covers the refusal's
// explicit requirement at the reconciler level, not just Evaluate's.
func TestAdoptionEmitsAnEventNamingEveryPoolConsidered(t *testing.T) {
	requireEnvtest(t)

	createNode(t, adoptiontest.TestNode, map[string]string{"kubernetes.io/hostname": adoptiontest.TestNode})

	poolA := adoptiontest.BasePool()
	poolA.Name = "pool-a"
	poolA.Spec.Path = "/var/lib/local-volume-a"
	createPool(t, poolA)

	poolB := adoptiontest.BasePool()
	poolB.Name = "pool-b"
	poolB.Spec.Path = "/var/lib/local-volume-b"
	createPool(t, poolB)

	// Outside both pools -- a containment refusal, which is the step
	// whose message names every pool considered.
	pv := createPV(t, requestedPV(adoptiontest.PVAtPath("/mnt/elsewhere/pvc-outside_default_legacy-onxfs")))

	r, recorder := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "pool-a") || !strings.Contains(event, "pool-b") {
			t.Fatalf("event = %q, want it to name both pools considered", event)
		}
	default:
		t.Fatal("no event was emitted for the containment refusal")
	}

	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("a LocalVolume was created for %q despite the refusal", pv.Name)
	}
}

// TestAdoptionWritesTheFullAdoptedSpec compares the ENTIRE created
// LocalVolumeSpec against a fully-specified expected value, one struct
// comparison covering all nine fields together. The narrower tests above
// (name, path, quotaMode, claim) each pin one field in isolation; nothing
// before this test asserted NodeID, PoolName, RequestedBytes,
// OvercommitPercent, Provenance or InodeLimitPerGiB at all, so a mutation
// to any of those six passed the whole suite.
func TestAdoptionWritesTheFullAdoptedSpec(t *testing.T) {
	requireEnvtest(t)

	createNode(t, adoptiontest.TestNode, map[string]string{
		"kubernetes.io/hostname":    adoptiontest.TestNode,
		"topology.example.com/rack": "rack-b",
	})
	pool := adoptiontest.BasePool()
	pool.Spec.NodeIdentityKey = "topology.example.com/rack"
	createdPool := createPool(t, pool)
	createNodeStatus(t, *adoptiontest.ReadyStatus()[adoptiontest.TestNode])

	pv := requestedPV(adoptiontest.LegacyPV())
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "tenant-a", Name: "data", UID: "abc-123"}
	pv = createPV(t, pv)

	r, _ := envReconciler(t)
	reconcileAdoption(t, r, pv.Name)

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("no LocalVolume named %q; adoption did not run", pv.Name)
	}

	want := v1alpha1.LocalVolumeSpec{
		NodeID:            "rack-b",
		PoolName:          createdPool.Name,
		Path:              adoptiontest.LegacyPath,
		RequestedBytes:    1 << 30, // adoptiontest.LegacyPV()'s 1Gi capacity, verbatim
		OvercommitPercent: 100,
		QuotaMode:         v1alpha1.QuotaModeAccount,
		Provenance:        v1alpha1.ProvenanceAdopted,
		InodeLimitPerGiB:  0,
		Claim:             &v1alpha1.ClaimRef{Namespace: "tenant-a", Name: "data", UID: "abc-123"},
	}
	if !reflect.DeepEqual(volume.Spec, want) {
		t.Fatalf("spec = %+v, want %+v", volume.Spec, want)
	}
}

// TestAdoptionRequeuesWhenNoPoolsServeTheNodeYet is RefusalNoPoolsOnNode's
// recoverability: a pool created after the annotation must be picked up
// without waiting on controller-runtime's ten-hour default resync, since
// nothing else touches this PV to retrigger the watch.
func TestAdoptionRequeuesWhenNoPoolsServeTheNodeYet(t *testing.T) {
	requireEnvtest(t)

	// Deliberately no pool at all: the node resolves, but pools.Select
	// against an empty pool list is empty.
	createNode(t, adoptiontest.TestNode, map[string]string{"kubernetes.io/hostname": adoptiontest.TestNode})

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	result := reconcileAdoption(t, r, pv.Name)

	if result.RequeueAfter <= 0 {
		t.Fatalf("RequeueAfter = %v, want > 0; RefusalNoPoolsOnNode is recoverable and this "+
			"PV is never touched again by whatever creates the missing pool", result.RequeueAfter)
	}
	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("a LocalVolume was created for %q despite the refusal", pv.Name)
	}
}

// TestAdoptionRequeuesWhenTheNodeIsNotYetReady is RefusalPoolNotServing's
// recoverability: the node agent publishing Ready is an event on a
// LocalVolumeNode, not on this PV, so nothing else retriggers Reconcile.
func TestAdoptionRequeuesWhenTheNodeIsNotYetReady(t *testing.T) {
	requireEnvtest(t)

	createNode(t, adoptiontest.TestNode, map[string]string{"kubernetes.io/hostname": adoptiontest.TestNode})
	createPool(t, adoptiontest.BasePool())
	// Deliberately no LocalVolumeNode status published at all.

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	r, _ := envReconciler(t)
	result := reconcileAdoption(t, r, pv.Name)

	if result.RequeueAfter <= 0 {
		t.Fatalf("RequeueAfter = %v, want > 0; RefusalPoolNotServing is recoverable once the "+
			"node agent publishes Ready", result.RequeueAfter)
	}
	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("a LocalVolume was created for %q despite the refusal", pv.Name)
	}
}

// TestAdoptionDoesNotRequeueOnAPermanentRefusal covers the other half of
// the split: RefusalNotALocalVolume cannot resolve itself, because
// nothing about the PV's own missing hostPath/local source changes
// without a human editing the object -- polling it would just waste a
// timer on a state that never moves.
func TestAdoptionDoesNotRequeueOnAPermanentRefusal(t *testing.T) {
	requireEnvtest(t)

	// adoptiontest.NFSPV(), not a bare source-less PV: the real apiserver requires
	// spec to declare SOME volume source, so a fixture with none at all
	// (which would otherwise be the most direct way to reach
	// RefusalNotALocalVolume) is rejected before Reconcile ever runs.
	// NFS is a real, valid, non-legacy source -- SourcePath() only reads
	// hostPath/local, so this still resolves to "" and refuses exactly
	// the same way.
	pv := createPV(t, requestedPV(adoptiontest.NFSPV()))
	r, _ := envReconciler(t)
	result := reconcileAdoption(t, r, pv.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; RefusalNotALocalVolume is permanent and a timer "+
			"here would just poll a PV that cannot change on its own", result.RequeueAfter)
	}
	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatalf("a LocalVolume was created for %q despite the refusal", pv.Name)
	}
}

// A deletion timestamp precludes adoption even when the annotations request it.
func TestAdoptionSkipsAPersistentVolumeThatIsBeingDeleted(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))
	if err := envClient.Delete(envtestCtx, pv); err != nil {
		t.Fatalf("deleting the PV to put it in Terminating: %v", err)
	}

	// The premise, verified rather than assumed: without pv-protection
	// holding it, the object would simply be gone and this test would
	// pass against any implementation at all.
	terminating := getPV(t, pv.Name)
	if terminating.DeletionTimestamp.IsZero() {
		t.Fatalf("PV %s has no deletionTimestamp after Delete; the fixture is not exercising "+
			"the gate (finalizers: %v)", pv.Name, terminating.Finalizers)
	}

	r, recorder := envReconciler(t)
	result := reconcileAdoption(t, r, pv.Name)

	if _, ok := getLocalVolume(t, pv.Name); ok {
		t.Fatal("a LocalVolume was created for a PersistentVolume that is being deleted; it " +
			"would outlive the PV, and the delete guard reads a missing PV as allow")
	}
	if _, present := getPV(t, pv.Name).Annotations[policy.AnnotationAdoptedAt]; present {
		t.Errorf("the terminating PV was annotated %s; nothing was adopted", policy.AnnotationAdoptedAt)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0: a deletion does not un-happen, so there is "+
			"nothing to retry", result.RequeueAfter)
	}

	// Not a refusal. The six Refusal classes are Evaluate's answers about
	// adoptability and every one of them emits a Warning event; this is
	// the caller's own gate, like Requested and AlreadyAdopted, and it is
	// logged instead -- an event on an object being deleted has a short
	// and unpredictable life.
	select {
	case event := <-recorder.Events:
		t.Errorf("an event was emitted for a terminating PV: %q", event)
	default:
	}
}

// TestAdoptionRefusesAPVLegacyGCIsCollecting pins the composition defect between
// adoption and legacy GC.
func TestAdoptionRefusesAPVLegacyGCIsCollecting(t *testing.T) {
	requireEnvtest(t)
	adoptionFixture(t)

	pv := createPV(t, requestedPV(adoptiontest.LegacyPV()))

	// GC's marked cleanup record shares the PV's name. Build it here rather than
	// running internal/controller/legacygc's reconciler, so this test pins adoption's
	// OWN handling of AlreadyExists rather than depending on legacygc's
	// behaviour to set the scene. No finalizer: this test never exercises
	// the delete/release path, and reconcileAdoption's own t.Cleanup
	// (registered below) deletes whatever carries this name when the test
	// ends, which would hang forever against a finalized object with no
	// node agent running in this suite to remove it.
	cleanupRecord := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pv.Name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            "worker-07",
			PoolName:          adoptiontest.TestPoolName,
			Path:              adoptiontest.LegacyPath,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeAccount,
			Provenance:        v1alpha1.ProvenanceNative,
			LegacyCleanup:     true,
		},
	}
	if err := envClient.Create(envtestCtx, cleanupRecord); err != nil {
		t.Fatalf("creating GC's marked cleanup record %s: %v", pv.Name, err)
	}

	r, recorder := envReconciler(t)
	result := reconcileAdoption(t, r, pv.Name)

	if _, present := getPV(t, pv.Name).Annotations[policy.AnnotationAdoptedAt]; present {
		t.Fatalf("PV %s was annotated %s while legacy GC's marked cleanup record still names "+
			"it; no adopted LocalVolume ever existed and AlreadyAdopted is a one-way latch, so "+
			"this PV would never be revisited",
			pv.Name, policy.AnnotationAdoptedAt)
	}

	volume, ok := getLocalVolume(t, pv.Name)
	if !ok {
		t.Fatalf("the LocalVolume named %q is gone; adoption must not touch GC's cleanup record", pv.Name)
	}
	if !volume.Spec.LegacyCleanup {
		t.Fatalf("LocalVolume %q no longer carries spec.legacyCleanup; adoption overwrote GC's "+
			"record instead of refusing", pv.Name)
	}

	if result.RequeueAfter <= 0 {
		t.Fatalf("RequeueAfter = %v, want > 0; adoption must retry once legacy GC's record is "+
			"gone", result.RequeueAfter)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "Warning") {
			t.Errorf("event = %q, want a Warning event -- an operator must be able to see that "+
				"legacy GC is collecting this volume", event)
		}
	default:
		t.Fatal("no event was emitted; an operator has no way to see that legacy GC is " +
			"collecting this volume instead of it being adopted")
	}
}
