// SPDX-License-Identifier: Apache-2.0

package grow_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/grow"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// Fixture constants: one baseline every row builds on, stating only its
// own deviation.
const (
	testNode       = "node-a"
	testPoolName   = "pool-a"
	testPoolPath   = "/var/lib/local-volume"
	testVolumePath = testPoolPath + "/pvc-adopted-0001_tenant-a_data"
	testNamespace  = "tenant-a"
	testClaimName  = "data"
	testClassName  = "legacy-onxfs"

	// oneGiB is the fixture's nominal starting request. Genuinely a
	// constant a reader can eyeball against gib in reconciler_test.go
	// rather than a second, differently-spelled 1<<30.
	oneGiB = 1 << 30
)

func envReconciler(t *testing.T) (*grow.Reconciler, *record.FakeRecorder) {
	t.Helper()
	// Buffered generously: WarnsButProceedsWhenTheGrowthOvercommitsThePool
	// fires two events from one Reconcile call.
	recorder := record.NewFakeRecorder(8)
	return &grow.Reconciler{
		Client:    envClient,
		APIReader: envClient,
		Recorder:  recorder,
	}, recorder
}

// testVolumeName derives a valid LocalVolume name from the test's own name, so
// each test gets its own object without a second name to keep in sync. t.Name() is
// CamelCase, which is not a valid RFC 1123 subdomain, hence the lowercasing.
func testVolumeName(t *testing.T) string {
	t.Helper()
	return strings.ToLower(t.Name())
}

func reconcileGrow(t *testing.T, r *grow.Reconciler, name string) reconcile.Result {
	t.Helper()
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

// createPool defaults projectIDRange when the fixture left it at its zero
// value -- the CRD requires a non-zero one and no test here cares which
// IDs get allocated, since this reconciler never allocates one itself.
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
// status against a real apiserver.
func createNodeStatus(t *testing.T, status v1alpha1.LocalVolumeNode) {
	t.Helper()
	bare := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: status.Name}}
	if err := envClient.Create(envtestCtx, bare); err != nil {
		t.Fatalf("creating LocalVolumeNode %s: %v", status.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, bare) })
	bare.Status = status.Status
	for i := range bare.Status.Conditions {
		if bare.Status.Conditions[i].LastTransitionTime.IsZero() {
			bare.Status.Conditions[i].LastTransitionTime = metav1.Now()
		}
	}
	if err := envClient.Status().Update(envtestCtx, bare); err != nil {
		t.Fatalf("writing status for LocalVolumeNode %s: %v", status.Name, err)
	}
}

// nodeStatusWithAllocatable is readyStatus() shaped for poolOvercommitted: a
// generous default so ordinary rows never trip the overcommit warning by accident.
// effectiveInodeLimitPerGiB stays 0 — "not published" — which models every row
// that never exercises the inode axis.
func nodeStatusWithAllocatable(allocatableBytes int64) v1alpha1.LocalVolumeNode {
	return nodeStatusFor(allocatableBytes, 0)
}

// fixtureFilesystemGiB is the size of every fixture filesystem below.
// Any size works; a round 1 TiB keeps the inode arithmetic exact
// (totalInodes / 2 / 1024 divides without remainder for every ratio
// these rows use).
const fixtureFilesystemGiB = 1024

// factsBacking returns the (totalBytes, inodesTotal) statfs pair of a filesystem
// whose raw quotient — the term DeriveInodeLimitPerGiB computes before any clamp —
// is exactly rawRatio.
func factsBacking(rawRatio int64) (totalBytes, inodesTotal int64) {
	return fixtureFilesystemGiB * oneGiB, rawRatio * 2 * fixtureFilesystemGiB
}

// nodeStatusFor is nodeStatusWithAllocatable extended with a pool whose filesystem
// backs `ratio` inodes per GiB: both the raw facts and the resolved snapshot the
// node would have published from them against an unchanged pool spec. Publishing
// both lets the two staleness rows below publish a snapshot that DISAGREES with
// the facts.
func nodeStatusFor(allocatableBytes, ratio int64) v1alpha1.LocalVolumeNode {
	status := v1alpha1.PoolStatus{
		Name: testPoolName, Path: testPoolPath,
		AllocatableBytes: allocatableBytes,
	}
	if ratio > 0 {
		status.TotalBytes, status.InodesTotal = factsBacking(ratio)
		status.EffectiveInodeLimitPerGiB = ratio
	}
	return v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: testNode},
		Status: v1alpha1.LocalVolumeNodeStatus{
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Healthy", Message: "node is healthy"},
			},
			Pools: []v1alpha1.PoolStatus{status},
		},
	}
}

// nodeStatusForDisagreeing publishes raw facts backing rawRatio while advertising a
// DIFFERENT resolved snapshot — the state a node is in between a pool spec edit and
// its next 60s pass. With a snapshot that agrees with the facts, the two staleness
// rows below are not representable at all.
func nodeStatusForDisagreeing(allocatableBytes, rawRatio, staleSnapshot int64) v1alpha1.LocalVolumeNode {
	node := nodeStatusFor(allocatableBytes, rawRatio)
	node.Status.Pools[0].EffectiveInodeLimitPerGiB = staleSnapshot
	return node
}

// fixtureNodeAndPool creates the node, pool and a generously-allocatable
// LocalVolumeNode status -- the minimum poolOvercommitted needs to
// resolve WITHOUT firing (every row except the one that wants the
// overcommit warning uses this).
func fixtureNodeAndPool(t *testing.T) {
	t.Helper()
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
	})
	createNodeStatus(t, nodeStatusWithAllocatable(1<<40)) // 1TiB: generous
}

func createNamespace(t *testing.T, name string) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := envClient.Create(envtestCtx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating namespace %s: %v", name, err)
	}
	// No cleanup: namespace deletion is asynchronous and envtest runs no GC
	// controller, so a Delete here would wedge in Terminating forever. Every test
	// reuses the same namespace name and the re-Create is idempotent.
}

func classAllowingExpansion(allow bool) *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: testClassName},
		Provisioner:          "localvolume.k8s.maxf.dev",
		AllowVolumeExpansion: &allow,
	}
}

func createStorageClass(t *testing.T, sc *storagev1.StorageClass) *storagev1.StorageClass {
	t.Helper()
	if err := envClient.Create(envtestCtx, sc); err != nil {
		t.Fatalf("creating StorageClass %s: %v", sc.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, sc) })
	return sc
}

// createPVC creates a Bound-looking PVC requesting requestBytes against
// testClassName, in testNamespace.
func createPVC(t *testing.T, requestBytes int64) *corev1.PersistentVolumeClaim {
	t.Helper()
	return createPVCWithPhase(t, requestBytes, corev1.ClaimBound)
}

// createPVCWithPhase is createPVC with an explicit status.phase --
// the Bound precondition needs an UNBOUND claim (phase left at its zero value,
// "") to fixture the precondition reconcilePVC now checks before ever
// attempting a patch.
func createPVCWithPhase(t *testing.T, requestBytes int64, phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	t.Helper()
	createNamespace(t, testNamespace)
	className := testClassName
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: testClaimName, Namespace: testNamespace},
		Spec:       pvcSpec(className, requestBytes),
	}
	if err := envClient.Create(envtestCtx, pvc); err != nil {
		t.Fatalf("creating PersistentVolumeClaim %s/%s: %v", testNamespace, testClaimName, err)
	}
	pvc.Status = corev1.PersistentVolumeClaimStatus{
		Phase: phase,
		Capacity: corev1.ResourceList{
			corev1.ResourceStorage: *resource.NewQuantity(requestBytes, resource.BinarySI),
		},
	}
	if err := envClient.Status().Update(envtestCtx, pvc); err != nil {
		t.Fatalf("writing status for PersistentVolumeClaim %s/%s: %v", testNamespace, testClaimName, err)
	}
	// Strips finalizers before deleting: the apiserver stamps every PVC with
	// pvc-protection on create and envtest runs no controller that removes it, so
	// a plain Delete would wedge the fixed namespace/name forever.
	t.Cleanup(func() {
		var current corev1.PersistentVolumeClaim
		if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: pvc.Namespace, Name: pvc.Name}, &current); err != nil {
			return
		}
		if len(current.Finalizers) > 0 {
			current.Finalizers = nil
			_ = envClient.Update(envtestCtx, &current)
		}
		_ = envClient.Delete(envtestCtx, &current)
	})
	return pvc
}

// pvcSpec sets VolumeName, measured rather than assumed to be load-bearing: the
// real apiserver refuses any spec change on an unbound claim, and no PV binding
// controller runs under envtest.
func pvcSpec(className string, requestBytes int64) corev1.PersistentVolumeClaimSpec {
	return corev1.PersistentVolumeClaimSpec{
		AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		StorageClassName: &className,
		VolumeName:       "pv-" + testClaimName,
		Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(requestBytes, resource.BinarySI),
			},
		},
	}
}

func growLabels() map[string]string {
	return map[string]string{enforcement.Label: string(enforcement.PolicyGrowToActual)}
}

// needsGrowingVolume models an adopted, Account-mode, Ready volume whose usage
// genuinely exceeds its request on the BYTE axis while comfortably fitting on the
// inode axis.
func needsGrowingVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: growLabels()},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            testNode,
			PoolName:          testPoolName,
			Path:              testVolumePath,
			RequestedBytes:    oneGiB,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeAccount,
			Provenance:        v1alpha1.ProvenanceAdopted,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:      v1alpha1.VolumePhaseReady,
			ProjectID:  12345,
			UsedBytes:  5 * oneGiB,
			InodesUsed: 1000,
			InodeLimit: 262144, // comfortably covers 1000 inodes used
		},
	}
}

// withClaim points the fixture at testNamespace/testClaimName.
func withClaim(volume *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	volume.Spec.Claim = &v1alpha1.ClaimRef{Namespace: testNamespace, Name: testClaimName}
	return volume
}

// createVolume creates a LocalVolume and, when the fixture carries a
// non-zero status, writes it through the status subresource -- the same
// two-step pattern createNodeStatus uses, and for the same reason: a
// plain Create does not persist status against a real apiserver.
func createVolume(t *testing.T, volume *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	status := volume.Status
	bare := volume.DeepCopy()
	bare.Status = v1alpha1.LocalVolumeStatus{}
	if err := envClient.Create(envtestCtx, bare); err != nil {
		t.Fatalf("creating LocalVolume %s: %v", volume.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, bare) })

	bare.Status = status
	for i := range bare.Status.Conditions {
		if bare.Status.Conditions[i].LastTransitionTime.IsZero() {
			bare.Status.Conditions[i].LastTransitionTime = metav1.Now()
		}
	}
	if err := envClient.Status().Update(envtestCtx, bare); err != nil {
		t.Fatalf("writing status for LocalVolume %s: %v", volume.Name, err)
	}
	return bare
}

func getVolume(t *testing.T, name string) *v1alpha1.LocalVolume {
	t.Helper()
	var volume v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); err != nil {
		t.Fatalf("reading LocalVolume %s: %v", name, err)
	}
	return &volume
}

func getPool(t *testing.T, name string) *v1alpha1.LocalVolumePool {
	t.Helper()
	var pool v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pool); err != nil {
		t.Fatalf("reading LocalVolumePool %s: %v", name, err)
	}
	return &pool
}

// realInodeRatioCeiling is internal/node/agent/capacity.go's
// inodeRatioCeiling, transcribed here for the same reason the whole
// function below is.
const realInodeRatioCeiling = 262_144

// realNodeRatio replicates the node's own volumeInodeRatio chain, written FRESH
// here rather than by calling this package's InForceInodeRatio: every row must
// score against what the REAL node-side resolution derives, not against this
// package's reasoning about it. A scoring helper missing the same clamp as the code
// under test agrees with the bug.
func realNodeRatio(
	t *testing.T, volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool, rawDerived int64,
) int64 {
	t.Helper()

	if ratio := volume.Spec.InodeLimitPerGiB; ratio > 0 {
		if max := pool.Spec.MaxInodeLimitPerGiB; max > 0 && ratio > max {
			ratio = max
		}
		return ratio
	}

	maxPerGiB := pool.Spec.MaxInodeLimitPerGiB
	if maxPerGiB <= 0 {
		maxPerGiB = realInodeRatioCeiling
	}

	if ratio := pool.Spec.InodeLimitPerGiB; ratio > 0 {
		if ratio > maxPerGiB {
			ratio = maxPerGiB
		}
		return ratio
	}

	if rawDerived <= 0 {
		t.Fatalf("this row reached the DERIVED ratio branch, but passed no stand-in for the "+
			"filesystem's own totalInodes/2/sizeGiB quotient (rawDerived=%d) -- its fixture no "+
			"longer means what it claims", rawDerived)
	}
	ceiling := maxPerGiB
	if ceiling > realInodeRatioCeiling {
		ceiling = realInodeRatioCeiling
	}
	ratio := rawDerived
	if ratio > ceiling {
		ratio = ceiling
	}
	if ratio == 0 {
		// DeriveInodeLimitPerGiB's own floor: zero means UNLIMITED to
		// the kernel, which is the escape hatch mandatory inode limits
		// exist to close. Unreachable given rawDerived > 0 and a ceiling
		// of at least 1, and transcribed anyway -- fidelity to the real
		// chain is this function's entire job.
		ratio = 1
	}
	return ratio
}

// realMinInodesPerVolume is internal/node/agent's own minimum argument to
// quota.DeriveInodeLimit -- uint64(pool.Spec.MinInodesPerVolume) --
// restated here rather than imported, matching the fresh-resolution
// discipline realNodeRatio documents above.
func realMinInodesPerVolume(pool *v1alpha1.LocalVolumePool) uint64 {
	return uint64(pool.Spec.MinInodesPerVolume)
}

func getPVC(t *testing.T, namespace, name string) *corev1.PersistentVolumeClaim {
	t.Helper()
	var pvc corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: namespace, Name: name}, &pvc); err != nil {
		t.Fatalf("reading PersistentVolumeClaim %s/%s: %v", namespace, name, err)
	}
	return &pvc
}

// drainEvents reads every event currently buffered on the recorder,
// without blocking once it is empty.
func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func containsSubstring(events []string, substr string) bool {
	for _, e := range events {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

// TestGrowToActualRaisesTheRequestToCoverUsageWithHeadroom is the basic
// byte-axis row: no PVC involved (claim nil), isolating the headroom
// arithmetic, the label clear and the growth event from the PVC/
// StorageClass machinery rows 3-5 exercise separately.
func TestGrowToActualRaisesTheRequestToCoverUsageWithHeadroom(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)

	fixture := needsGrowingVolume(testVolumeName(t))
	before := createVolume(t, fixture)

	r, recorder := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes <= after.Status.UsedBytes {
		t.Fatalf("requestedBytes = %d, want > usedBytes %d (with margin)",
			after.Spec.RequestedBytes, after.Status.UsedBytes)
	}
	if after.Spec.RequestedBytes <= before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes = %d, want > the original request %d",
			after.Spec.RequestedBytes, before.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "Warning") {
		t.Fatalf("no Warning event recorded; events = %v", events)
	}

	// The noise-reduction cheap fix was
	// correct in code but unpinned by any test. A bytes-only grow must
	// name only the axis that changed.
	if containsSubstring(events, "requestedBytes") == false {
		t.Fatalf("no event names requestedBytes; events = %v", events)
	}
	if containsSubstring(events, "inodeLimitPerGiB") {
		t.Fatalf("an event named inodeLimitPerGiB on a bytes-only grow; events = %v", events)
	}
}

// Row 2: byte growth alone cannot cover the target even under the real published
// ratio, so an explicit override must be written.
func TestGrowToActualRaisesTheInodeRatioWhenTheDerivedRatingStillWouldNotCover(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath, MaxInodeLimitPerGiB: 2_000_000},
	})
	createNodeStatus(t, nodeStatusFor(1<<40, 10_000)) // published ratio: 10000

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 5_000_000
	fixture.Status.InodeLimit = 10_000 // far below inodesUsed
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)
	if after.Spec.InodeLimitPerGiB <= 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want a positive explicit override", after.Spec.InodeLimitPerGiB)
	}
	if after.Spec.RequestedBytes <= after.Status.UsedBytes {
		t.Fatalf("requestedBytes = %d, want > usedBytes %d", after.Spec.RequestedBytes, after.Status.UsedBytes)
	}

	// RequiredInodeRatio's own guarantee is minimum-INDEPENDENT by
	// design (see its doc comment), so this sweep across floors this
	// reconciler cannot see is still worth pinning on its own terms.
	for _, minimum := range []uint64{0, 1, 8192, 1_000_000} {
		derived := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(after.Spec.InodeLimitPerGiB), minimum)
		if int64(derived) < after.Status.InodesUsed {
			t.Fatalf("DeriveInodeLimit(requestedBytes=%d, ratio=%d, minimum=%d) = %d, want >= inodesUsed %d",
				after.Spec.RequestedBytes, after.Spec.InodeLimitPerGiB, minimum, derived, after.Status.InodesUsed)
		}
	}

	// Still honoured: scored against THIS pool's
	// actual resolution and actual minimum, via realNodeRatio (written
	// fresh, not this package's own arithmetic).
	realRatio := realNodeRatio(t, after, pool, 0)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d",
			realRating, after.Status.InodesUsed)
	}

	// NON-DEGRADATION, not merely coverage. The do-nothing rating uses the original
	// published ratio at the grown size — what the node would apply with no override
	// — and the rating this grow produced must be at least that good, or the
	// reconciler made the inode axis worse while reporting success.
	doNothingRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), 10_000, realMinInodesPerVolume(pool))
	if realRating < doNothingRating {
		t.Fatalf("actual rating %d is BELOW the do-nothing rating %d -- this grow made the inode "+
			"axis worse than doing nothing", realRating, doNothingRating)
	}
	t.Logf("row 2 (byte grow cannot cover): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 1: status.inodeLimit is under the request today, so a shortfall fires — but
// the byte grow alone raises the rating, under the same published ratio, well past
// inodesUsed. Writing an explicit override here would RATCHET THE RATING DOWN, and
// permanently, because an explicit override is used as-is by the node from then on.
func TestGrowToActualRaisesTheRequestButLeavesTheInodeRatioAloneWhenByteGrowthAlreadyCoversIt(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
	})
	createNodeStatus(t, nodeStatusFor(1<<40, 262_144)) // published ratio: 262144

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Spec.RequestedBytes = oneGiB
	fixture.Status.UsedBytes = 5 * oneGiB
	fixture.Status.InodesUsed = 300_000
	fixture.Status.InodeLimit = 262_144
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)
	if after.Spec.RequestedBytes <= after.Status.UsedBytes {
		t.Fatalf("requestedBytes = %d, want > usedBytes %d", after.Spec.RequestedBytes, after.Status.UsedBytes)
	}

	// SCORING FIRST, mechanism second: asserting "no override was written" first meant
	// any mutation that wrote one died there and the non-degradation check never ran.
	// Scoring first also makes the failure message the informative one.
	realRatio := realNodeRatio(t, after, pool, 262_144)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution at the grown size would derive %d, which does "+
			"not cover inodesUsed %d -- this fixture's premise (byte growth alone suffices) does "+
			"not hold", realRating, after.Status.InodesUsed)
	}

	// NON-DEGRADATION, from a ratio that does NOT read the object the reconciler just
	// wrote. Computing the do-nothing rating from realRatio asserted X != X and could
	// never fail — proven by disabling the skip, which collapsed the rating and still
	// passed.
	const publishedRatio = 262_144
	doNothingRating := quota.DeriveInodeLimit(
		uint64(after.Spec.RequestedBytes), publishedRatio, realMinInodesPerVolume(pool))
	if int64(doNothingRating) <= after.Status.InodesUsed {
		t.Fatalf("do-nothing rating %d is at or below inodesUsed %d, so the non-degradation "+
			"assertion below is implied by the coverage assertion above and cannot discriminate "+
			"anything -- this row exists precisely to be INDEPENDENT of coverage",
			doNothingRating, after.Status.InodesUsed)
	}
	if realRating < doNothingRating {
		t.Fatalf("inode rating %d is below the rating without an override (%d)", realRating, doNothingRating)
	}
	t.Logf("row 1 (byte grow alone covers): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)

	if after.Spec.InodeLimitPerGiB != 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want 0 (no override): the byte grow alone, under the "+
			"PUBLISHED ratio, already covers inodesUsed with margin -- writing an override here "+
			"would lower the rating", after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 3: the byte grow's own ratio covers inodesUsed EXACTLY at the grown size —
// zero natural margin — which is still short of the margin-padded target. Margin
// is wanted, not mere coverage, so this must fall toward writing an override.
func TestGrowToActualWritesAnOverrideAtTheExactCoverageBoundary(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath, InodeLimitPerGiB: 40_000},
	})
	createNodeStatus(t, nodeStatusFor(1<<40, 40_000)) // published ratio matches the pool's explicit one

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 240_000
	fixture.Status.InodeLimit = 40_000 // DeriveInodeLimit(1GiB, 40000, 8192) = 40000, ratio-derived
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)
	if after.Spec.InodeLimitPerGiB <= 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want a positive explicit override: exact coverage of "+
			"raw usage is not the same as covering the margin-padded target",
			after.Spec.InodeLimitPerGiB)
	}
	if after.Spec.InodeLimitPerGiB <= 40_000 {
		t.Fatalf("inodeLimitPerGiB = %d, want > the pool's own 40000: the grow must raise the "+
			"ratio, not merely restate it, to clear the margin", after.Spec.InodeLimitPerGiB)
	}

	realRatio := realNodeRatio(t, after, pool, 0)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d",
			realRating, after.Status.InodesUsed)
	}

	// Non-degradation: the do-nothing rating uses the unchanged published ratio at
	// the grown size, which is the fixture's own premise, and the written override
	// must be at least that good. NOT INDEPENDENT — see row 2's note.
	doNothingRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), 40_000, realMinInodesPerVolume(pool))
	if realRating < doNothingRating {
		t.Fatalf("actual rating %d is BELOW the do-nothing rating %d -- this grow made the inode "+
			"axis worse than doing nothing", realRating, doNothingRating)
	}
	t.Logf("row 3 (exact coverage boundary): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 4: the true published ratio is chosen so that status.inodeLimit lands EXACTLY
// on the pool's minimum floor. That coincidence was the single most dangerous state
// the reconstruction-based implementations could be in — one read it as a safely
// exceeded ratio and skipped, the other treated every such coincidence as
// untrustworthy and computed an override even when growth alone sufficed.
func TestGrowToActualReadsThePublishedRatioEvenWhenStatusInodeLimitCoincidesWithTheFloor(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath}, // pure CRD defaults: minInodesPerVolume=8192
	})
	createNodeStatus(t, nodeStatusFor(1<<40, 2_000)) // published ratio: 2000 -- the TRUE ratio

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 20_000
	fixture.Status.InodeLimit = 8_192 // coincides with the CRD-default floor
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)
	if after.Spec.InodeLimitPerGiB <= 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want a positive explicit override: growth alone under "+
			"the published ratio (2000) still falls short",
			after.Spec.InodeLimitPerGiB)
	}

	realRatio := realNodeRatio(t, after, pool, 2_000)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d",
			realRating, after.Status.InodesUsed)
	}

	// Non-degradation: the do-nothing rating uses the TRUE published ratio at the
	// grown size, the number a naive "coincidence is harmless" implementation could
	// permanently pin below. NOT INDEPENDENT — see row 2's note.
	doNothingRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), 2_000, realMinInodesPerVolume(pool))
	if realRating < doNothingRating {
		t.Fatalf("inode rating %d is below the rating without an override (%d)", realRating, doNothingRating)
	}
	t.Logf("row 4 (published ratio despite floor coincidence): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 5: effectiveInodeLimitPerGiB is a SNAPSHOT of the node's resolution as of its
// last pass, republished on a 60s resync, so an admin who raises the pool's own
// ratio is read stale for up to a minute.
func TestGrowToActualPrefersThePoolsOwnRatioOverTheNodesStaleSnapshot(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		// The admin JUST raised this from 2000 to 100000. Well under the
		// CRD's default maxInodeLimitPerGiB (262144), so the CEL rule
		// admits it and no clamp applies.
		Spec: v1alpha1.LocalVolumePoolSpec{Path: testPoolPath, InodeLimitPerGiB: 100_000},
	})
	// The node's LAST pass, before the raise: it still advertises 2000.
	createNodeStatus(t, nodeStatusFor(1<<40, 2_000))

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 20_000
	fixture.Status.InodeLimit = 8_192 // derived under the OLD ratio, so a shortfall fires
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)

	// Scoring first, mechanism second (see row 1's note).
	realRatio := realNodeRatio(t, after, pool, 0)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d",
			realRating, after.Status.InodesUsed)
	}

	// The do-nothing ratio is the pool's CURRENT explicit ratio, written
	// as a literal: what the node will apply on its very next pass with
	// no override on this volume at all. It must never be re-derived
	// from `after`, which carries whatever the reconciler just wrote.
	const poolRatioNow = 100_000
	doNothingRating := quota.DeriveInodeLimit(
		uint64(after.Spec.RequestedBytes), poolRatioNow, realMinInodesPerVolume(pool))
	if int64(doNothingRating) <= after.Status.InodesUsed {
		t.Fatalf("do-nothing rating %d is at or below inodesUsed %d, so the non-degradation "+
			"assertion below would be implied by the coverage assertion above -- this row must "+
			"stay INDEPENDENT of coverage", doNothingRating, after.Status.InodesUsed)
	}
	if realRating < doNothingRating {
		t.Fatalf("actual rating %d is BELOW the do-nothing rating %d -- this grow made the inode "+
			"axis %.1fx worse than doing nothing, permanently, while reporting success (F4a)",
			realRating, doNothingRating, float64(doNothingRating)/float64(realRating))
	}
	t.Logf("row 5 (stale published ratio): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)

	if after.Spec.InodeLimitPerGiB != 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want 0 (no override): the raised pool ratio (100000) "+
			"applied to the grown request already covers the target, so any override written "+
			"here is a downgrade the volume can never recover from", after.Spec.InodeLimitPerGiB)
	}
	if after.Spec.RequestedBytes <= after.Status.UsedBytes {
		t.Fatalf("requestedBytes = %d, want > usedBytes %d", after.Spec.RequestedBytes, after.Status.UsedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 5b, the permanent variant: maxInodeLimitPerGiB was RAISED. The node published
// its snapshot while the old, lower max was in force, so that snapshot now
// UNDERSTATES what the node will apply — and clamping only bounds a snapshot from
// above, so it cannot restore what a stale clamp took away.
func TestGrowToActualRederivesWhenThePoolsMaxWasRaisedSinceTheNodePublished(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		// Just raised from 20000. The CRD default is this value, so this
		// is the ordinary state of a pool whose max was once lowered and
		// has been put back.
		Spec: v1alpha1.LocalVolumePoolSpec{Path: testPoolPath, MaxInodeLimitPerGiB: 262_144},
	})
	// The node's last pass ran under the OLD max: facts back 200,000,
	// but the snapshot it published was clamped to 20,000.
	createNodeStatus(t, nodeStatusForDisagreeing(1<<40, 200_000, 20_000))

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 500_000
	fixture.Status.InodeLimit = 20_000 // derived under the old max, so a shortfall fires
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)

	// Scoring first, mechanism second (see row 1's note). rawDerived is
	// the filesystem's own unchanged quotient -- only the pool's max
	// moved.
	realRatio := realNodeRatio(t, after, pool, 200_000)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d",
			realRating, after.Status.InodesUsed)
	}

	// The do-nothing ratio is what the node's next pass will derive from
	// facts it has already published, under the max the pool carries
	// NOW: 200,000. A literal, because nothing in the reconcile can move
	// it and re-deriving it from `after` would read whatever was just
	// written.
	const nextPassRatio = 200_000
	doNothingRating := quota.DeriveInodeLimit(
		uint64(after.Spec.RequestedBytes), nextPassRatio, realMinInodesPerVolume(pool))
	if int64(doNothingRating) <= after.Status.InodesUsed {
		t.Fatalf("do-nothing rating %d is at or below inodesUsed %d, so the non-degradation "+
			"assertion below would be implied by the coverage assertion above -- this row must "+
			"stay INDEPENDENT of coverage", doNothingRating, after.Status.InodesUsed)
	}
	if realRating < doNothingRating {
		t.Fatalf("actual rating %d is BELOW the do-nothing rating %d -- this grow made the inode "+
			"axis %.1fx worse than doing nothing, PERMANENTLY, from a snapshot clamped by a max "+
			"the pool no longer carries (F5b)",
			realRating, doNothingRating, float64(doNothingRating)/float64(realRating))
	}
	t.Logf("row 5b (max raised since publication): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)

	if after.Spec.InodeLimitPerGiB != 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want 0 (no override): the facts back 200000/GiB and the "+
			"pool's max no longer clamps them, so the byte grow alone already covers the target",
			after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// Row 5a, the transient variant, and the one a clamp is structurally incapable of
// catching: pool.spec.inodeLimitPerGiB was REMOVED, which is legal. The snapshot
// came from the EXPLICIT branch while the next pass takes the DERIVED one — a
// change of branch, not of magnitude, so no upper bound on the snapshot can see it.
func TestGrowToActualRederivesWhenThePoolsOwnRatioWasRemovedSinceTheNodePublished(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		// inodeLimitPerGiB deliberately absent: it was just removed.
		Spec: v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
	})
	// The node's last pass ran while the pool still carried 100000, so
	// its snapshot came from the explicit branch. The facts underneath
	// back only 2,000.
	createNodeStatus(t, nodeStatusForDisagreeing(1<<40, 2_000, 100_000))

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 20_000
	fixture.Status.InodeLimit = 8_192
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)

	// THE discriminating assertion for this row: scored against what the
	// node will actually apply (2,000 from the facts), not what it last
	// advertised (100,000 from a branch it will not take again).
	realRatio := realNodeRatio(t, after, pool, 2_000)
	realRating := quota.DeriveInodeLimit(uint64(after.Spec.RequestedBytes), uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(realRating) < after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution derives %d, which does not cover inodesUsed %d -- "+
			"the grow reported success against a snapshot from a branch the node no longer takes "+
			"(F5a)", realRating, after.Status.InodesUsed)
	}

	const nextPassRatio = 2_000
	doNothingRating := quota.DeriveInodeLimit(
		uint64(after.Spec.RequestedBytes), nextPassRatio, realMinInodesPerVolume(pool))
	if realRating < doNothingRating {
		t.Fatalf("actual rating %d is BELOW the do-nothing rating %d -- this grow made the inode "+
			"axis worse than doing nothing", realRating, doNothingRating)
	}
	t.Logf("row 5a (pool ratio removed since publication): real rating %d, do-nothing rating %d, margin %d",
		realRating, doNothingRating, int64(realRating)-after.Status.InodesUsed)

	if after.Spec.InodeLimitPerGiB <= 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want a positive override: the facts back only 2000/GiB, "+
			"so growth alone rates this volume at 12,000 against 20,000 inodes on disk",
			after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present after a successful grow: %v", after.Labels)
	}
}

// F4b, the mirror image of row 5: maxInodeLimitPerGiB can be LOWERED below a value
// the node has already published, since the CRD rule constrains it only against the
// pool's own ratio. The published field is then an OVERSTATEMENT of what the node
// will apply, and an overstated in-force ratio fires the skip on capacity that will
// never exist.
func TestGrowToActualClampsThePublishedRatioByThePoolsCurrentMax(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		// Lowered since the node last published. No explicit
		// inodeLimitPerGiB, so the CEL rule has nothing to object to.
		Spec: v1alpha1.LocalVolumePoolSpec{Path: testPoolPath, MaxInodeLimitPerGiB: 20_000},
	})
	// Published while the max was still high: 200,000, ten times what
	// the pool now permits.
	createNodeStatus(t, nodeStatusFor(1<<40, 200_000))

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 500_000
	fixture.Status.InodeLimit = 200_000 // derived under the old max
	before := createVolume(t, fixture)

	r, recorder := envReconciler(t)
	result := reconcileGrow(t, r, fixture.Name)

	// The remedy this refusal names writes an object this reconciler does not watch,
	// and an idle LocalVolume produces no watch event of its own — so without this
	// timer the operator's exact remedy retries nothing at all.
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile returned %+v: the inode-ratio clamp refusal must requeue itself, "+
			"because raising maxInodeLimitPerGiB produces no LocalVolume event to wake this "+
			"reconciler on", result)
	}

	after := getVolume(t, fixture.Name)
	pool := getPool(t, testPoolName)

	// The fixture's own premise, pinned: under the pool's CURRENT max
	// the node cannot back this volume's inode usage at any request size
	// this grow would produce. rawDerived is the filesystem's unchanged
	// quotient (200,000) -- only the pool's max moved.
	realRatio := realNodeRatio(t, after, pool, 200_000)
	// Scored at the size this grow WOULD have produced (5 GiB used ->
	// 6 GiB requested), because that is the state the skip would have
	// declared covered: 20,000 x 6 = 120,000, against 500,000 inodes
	// already on disk. The volume itself stays at 1 GiB, since the
	// whole transition refuses.
	const grownBytes = 6 * oneGiB
	wouldBeRating := quota.DeriveInodeLimit(grownBytes, uint64(realRatio), realMinInodesPerVolume(pool))
	if int64(wouldBeRating) >= after.Status.InodesUsed {
		t.Fatalf("the REAL node-side resolution would derive %d at the grown size, which already "+
			"covers inodesUsed %d -- this row's premise (a lowered max that the published value "+
			"overstates) does not hold", wouldBeRating, after.Status.InodesUsed)
	}
	t.Logf("row 6 (lowered max): real ratio %d, which would rate %d at the grown size against "+
		"inodesUsed %d -- refusing is correct", realRatio, wouldBeRating, after.Status.InodesUsed)

	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d; the pool's lowered max cannot back this "+
			"volume's inode usage, so the whole transition must refuse rather than report success",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d", before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared: without the clamp the skip fires on the " +
			"overstated published ratio (200000) and reports success, leaving a real rating of " +
			"120,000 against 500,000 inodes used and nothing naming why the guard then refuses")
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "20000") {
		t.Fatalf("no event names the pool's current clamp (20000); events = %v", events)
	}
	if !containsSubstring(events, "83627") {
		t.Fatalf("no event names the required ratio (83627); events = %v", events)
	}
}

// R1: a volume already carrying an explicit ratio that EXCEEDS a stock pool's
// maxInodeLimitPerGiB. The node clamps a volume's own ratio too, so the ratio
// genuinely in force is the clamped one, and status.inodeLimit reflects that.
func TestGrowToActualClampsTheVolumesOwnRatioToThePoolsMaxBeforeDecidingToSkip(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t) // stock: maxInodeLimitPerGiB defaults to 262144

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Spec.InodeLimitPerGiB = 500_000 // exceeds the pool's max
	fixture.Status.InodesUsed = 2_000_000
	fixture.Status.InodeLimit = 262_144 // what the node ACTUALLY applies -- the clamped value
	before := createVolume(t, fixture)

	r, recorder := envReconciler(t)
	result := reconcileGrow(t, r, fixture.Name)

	// The remedy this refusal names writes an object this reconciler does not watch,
	// and an idle LocalVolume produces no watch event of its own — so without this
	// timer the operator's exact remedy retries nothing at all.
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile returned %+v: the inode-ratio clamp refusal must requeue itself, "+
			"because raising maxInodeLimitPerGiB produces no LocalVolume event to wake this "+
			"reconciler on", result)
	}

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d; the correctly-clamped candidate (333654) "+
			"exceeds the pool's max (262144), so the whole transition must refuse, not grow",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d; a buggy unclamped read (500000) would "+
			"have skipped silently instead -- neither is a write, but this assertion is here to "+
			"catch a partial-write regression specifically",
			before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared; the buggy unclamped-read version of this function " +
			"would have cleared it via a silent, wrong skip -- the fix must refuse loudly instead")
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "262144") {
		t.Fatalf("no event names the pool's actual clamp (262144); events = %v", events)
	}
	if !containsSubstring(events, "333654") && !containsSubstring(events, "maxInodeLimitPerGiB") {
		t.Fatalf("no event names the required ratio or the remedy; events = %v", events)
	}
}

// Explicit absence handling: the volume follows the pool's resolution, but this node
// has not published a PoolStatus for the pool at all.
func TestGrowToActualRefusesWhenTheNodeHasNotPublishedInodeCapacity(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
	})
	// Deliberately no LocalVolumeNode status published at all -- not
	// even an empty Pools entry.

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 50_000
	fixture.Status.InodeLimit = 10_000 // some past publication; the node has since gone quiet
	before := createVolume(t, fixture)

	r, recorder := envReconciler(t)
	result := reconcileGrow(t, r, fixture.Name)

	// A self-driven retry: nothing else re-enters this reconciler when the node
	// finally publishes, since only LocalVolume is watched and the node agent's pass
	// over an idle volume bumps no resourceVersion. The branch is ordinary rather
	// than exotic — every NotReady node refuses every labelled volume on it.
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile returned %+v: the absence refusal must requeue itself, because the "+
			"node publishing its PoolStatus produces no LocalVolume event to wake this "+
			"reconciler on", result)
	}

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d while the node had not published inode "+
			"capacity for this pool", before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d while the node had not published inode "+
			"capacity for this pool -- guessing here risks a silent downgrade if the unseen real "+
			"ratio is higher than any candidate this reconciler could compute",
			before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared while the node had not published inode capacity; " +
			"it must be retained so a retry once the node publishes needs no re-labelling")
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "not published") {
		t.Fatalf("no event names the unpublished node status as the reason; events = %v", events)
	}
}

// The same inode numbers as the row-2 test, but against a stock pool carrying
// only the CRD's default max. An override the node will not honour is worse than
// not growing at all: without this guard GrowToActual reports success and clears
// the label, the node clamps the ratio back, and the admission guard's generic
// remedy sends the operator straight back into the same loop with the clamp named
// nowhere.
func TestGrowToActualRefusesWhenTheRequiredInodeRatioExceedsThePoolsMax(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath}, // stock: no explicit maxInodeLimitPerGiB
	})
	createNodeStatus(t, nodeStatusFor(1<<40, 10_000)) // published ratio: 10000

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.InodesUsed = 5_000_000
	fixture.Status.InodeLimit = 10_000 // far below inodesUsed
	before := createVolume(t, fixture)

	r, recorder := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d; the whole transition must refuse when "+
			"the required inode ratio exceeds the pool's max, exactly as it refuses on the "+
			"StorageClass gate", before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d; nothing should change on this refusal",
			before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared on the inode-ratio-clamped refusal path; it must " +
			"be retained so a retry after `kubectl patch localvolumepool` needs no re-labelling")
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "maxInodeLimitPerGiB") {
		t.Fatalf("no event named the kubectl patch localvolumepool remedy; events = %v", events)
	}
	if !containsSubstring(events, testPoolName) {
		t.Fatalf("no event named the pool %q; events = %v", testPoolName, events)
	}
	if !containsSubstring(events, "262144") {
		t.Fatalf("no event named the pool's actual clamp (262144, the CRD default); events = %v", events)
	}
}

// TestGrowToActualRefusesWhenTheStorageClassDoesNotAllowExpansion is
// The common case: change NOTHING AT ALL, and leave the label in
// place for a retry after the operator's one-line remedy.
func TestGrowToActualRefusesWhenTheStorageClassDoesNotAllowExpansion(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)
	createStorageClass(t, classAllowingExpansion(false))
	createPVC(t, oneGiB)

	fixture := withClaim(needsGrowingVolume(testVolumeName(t)))
	before := createVolume(t, fixture)
	beforePVC := getPVC(t, testNamespace, testClaimName)

	r, recorder := envReconciler(t)
	result := reconcileGrow(t, r, fixture.Name)

	// The remedy this refusal names patches the StorageClass, an object this
	// reconciler does not watch, and an idle LocalVolume produces no watch event of
	// its own — so without this timer the operator's exact remedy retries nothing.
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile returned %+v: the StorageClass refusal must requeue itself, because "+
			"patching the StorageClass produces no LocalVolume event to wake this reconciler on",
			result)
	}

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d; change NOTHING when the "+
			"class does not allow expansion", before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d; nothing should change on this refusal",
			before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared on the StorageClass refusal path; it must be " +
			"retained so a retry after `kubectl patch storageclass` needs no re-labelling")
	}

	afterPVC := getPVC(t, testNamespace, testClaimName)
	if !afterPVC.Spec.Resources.Requests.Storage().Equal(*beforePVC.Spec.Resources.Requests.Storage()) {
		t.Fatalf("PVC request changed from %s to %s; the PVC must not be touched "+
			"either", beforePVC.Spec.Resources.Requests.Storage(), afterPVC.Spec.Resources.Requests.Storage())
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "kubectl patch storageclass") {
		t.Fatalf("no event named the kubectl patch storageclass remedy; events = %v", events)
	}
	if !containsSubstring(events, testClassName) {
		t.Fatalf("no event named the StorageClass %q; events = %v", testClassName, events)
	}
}

// TestGrowToActualPatchesThePVCWhenTheClassAllowsExpansion is the mirror
// of the refusal row: the class allows expansion, so both the PVC and
// the volume spec grow.
func TestGrowToActualPatchesThePVCWhenTheClassAllowsExpansion(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)
	createStorageClass(t, classAllowingExpansion(true))
	createPVC(t, oneGiB)

	fixture := withClaim(needsGrowingVolume(testVolumeName(t)))
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	afterPVC := getPVC(t, testNamespace, testClaimName)

	wantQuantity := resource.NewQuantity(after.Spec.RequestedBytes, resource.BinarySI)
	if !afterPVC.Spec.Resources.Requests.Storage().Equal(*wantQuantity) {
		t.Fatalf("PVC request = %s, want %s to match the grown volume spec",
			afterPVC.Spec.Resources.Requests.Storage(), wantQuantity)
	}
	if after.Spec.RequestedBytes <= oneGiB {
		t.Fatalf("requestedBytes = %d, want > the original 1GiB request", after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatal("enforcement label still present after a successful grow")
	}
}

// Pins the nil-claim contract explicitly: with spec.claim == nil there is no
// StorageClass or PVC fixture at all, so a reconciler that tried to resolve one
// anyway would panic or fail to find it rather than merely happening not to need it.
func TestGrowToActualProceedsWithNoPVCWhenClaimIsNil(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)

	fixture := needsGrowingVolume(testVolumeName(t))
	if fixture.Spec.Claim != nil {
		t.Fatal("fixture premise violated: needsGrowingVolume must not set spec.claim")
	}
	createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes <= oneGiB {
		t.Fatalf("requestedBytes = %d, want > the original 1GiB request", after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatal("enforcement label still present after a successful grow")
	}
}

// TestGrowToActualRefusesWhileStamping fixtures a volume mid-walk:
// usage looks like it needs growing, but phase Stamping means it is not
// final. A request computed from it would be the same
// defect as a transition approved from it.
func TestGrowToActualRefusesWhileStamping(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Status.Phase = v1alpha1.VolumePhaseStamping
	before := createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d while Stamping; usage is incomplete and "+
			"must not drive growth", before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared while Stamping; nothing here resolved anything")
	}
}

// TestGrowToActualIgnoresNativeVolumes uses a DISCRIMINATING fixture:
// usage that would trigger growth were this volume Adopted. Only
// Provenance differs from needsGrowingVolume, so a reconciler that
// dropped (or never checked) the provenance guard would grow this volume
// too, and this test would catch it.
func TestGrowToActualIgnoresNativeVolumes(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Spec.Provenance = v1alpha1.ProvenanceNative
	before := createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d on a Native volume",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared on a Native volume; it is untouched, not resolved")
	}
}

// TestGrowToActualIgnoresVolumesAlreadyInEnforce is
// TestGrowToActualIgnoresNativeVolumes' mirror on the other guard:
// usage that would trigger growth, on a volume already in Enforce.
func TestGrowToActualIgnoresVolumesAlreadyInEnforce(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)

	fixture := needsGrowingVolume(testVolumeName(t))
	fixture.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
	before := createVolume(t, fixture)

	r, _ := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d on a volume already in Enforce",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared on a volume already in Enforce; it is untouched")
	}
}

// TestGrowToActualWarnsButProceedsWhenTheGrowthOvercommitsThePool sets
// the node's allocatable capacity for this pool far below the
// reservation delta growth will need, so the advisory check
// fires -- and confirms it does NOT block the grow.
func TestGrowToActualWarnsButProceedsWhenTheGrowthOvercommitsThePool(t *testing.T) {
	requireEnvtest(t)
	createNode(t, testNode, map[string]string{"kubernetes.io/hostname": testNode})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
	})
	createNodeStatus(t, nodeStatusWithAllocatable(1<<20)) // 1MiB: far below the coming delta

	fixture := needsGrowingVolume(testVolumeName(t))
	createVolume(t, fixture)

	r, recorder := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes <= oneGiB {
		t.Fatalf("requestedBytes = %d, want > the original 1GiB request even though the pool "+
			"is overcommitted -- overcommit warns, it does not refuse", after.Spec.RequestedBytes)
	}

	events := drainEvents(recorder)
	if len(events) < 2 {
		t.Fatalf("got %d events, want at least 2 (the grow event and the overcommit warning): %v",
			len(events), events)
	}
	if !containsSubstring(events, "overcommit") && !containsSubstring(events, "Overcommit") &&
		!containsSubstring(events, "allocatable") {
		t.Fatalf("no event names the pool overcommit; events = %v", events)
	}
}

// Fixtures a volume whose usage already fits under its current request and rating,
// so only the label is stale. A PVC is present specifically to prove it is left
// untouched.
func TestGrowToActualIsIdempotentWhenNothingNeedsGrowing(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)
	createStorageClass(t, classAllowingExpansion(false))
	createPVC(t, 10*oneGiB)

	fixture := withClaim(needsGrowingVolume(testVolumeName(t)))
	fixture.Spec.RequestedBytes = 10 * oneGiB
	fixture.Status.UsedBytes = oneGiB // comfortably fits
	fixture.Status.InodesUsed = 1000
	fixture.Status.InodeLimit = 262144 // comfortably fits
	before := createVolume(t, fixture)
	beforePVC := getPVC(t, testNamespace, testClaimName)

	r, recorder := envReconciler(t)
	reconcileGrow(t, r, fixture.Name)

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d; usage already fit, nothing needed growing",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if after.Spec.InodeLimitPerGiB != before.Spec.InodeLimitPerGiB {
		t.Fatalf("inodeLimitPerGiB changed from %d to %d; usage already fit",
			before.Spec.InodeLimitPerGiB, after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatal("enforcement label still present; the idempotent path must still clear it")
	}

	afterPVC := getPVC(t, testNamespace, testClaimName)
	if afterPVC.ResourceVersion != beforePVC.ResourceVersion {
		t.Fatalf("PVC resourceVersion changed from %q to %q; nothing needed growing, so the PVC "+
			"must not be written at all", beforePVC.ResourceVersion, afterPVC.ResourceVersion)
	}

	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("got %d event(s) on the idempotent path, want none: %v -- nothing needed "+
			"growing, so no Warning naming a change should fire", len(events), events)
	}
}

// A claim that exists but has not bound yet. reconcilePVC checks this as a
// PRECONDITION, before resolving the StorageClass or attempting a patch: the real
// apiserver refuses any request change on an unbound claim, so without the check
// the same refusal arrives a round trip later as a bare patch error with no event
// and no remedy, retried indefinitely.
func TestGrowToActualRefusesWhenThePVCIsNotBoundYet(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)
	createStorageClass(t, classAllowingExpansion(true))
	createPVCWithPhase(t, oneGiB, corev1.ClaimPending)

	fixture := withClaim(needsGrowingVolume(testVolumeName(t)))
	before := createVolume(t, fixture)
	beforePVC := getPVC(t, testNamespace, testClaimName)

	r, recorder := envReconciler(t)
	result := reconcileGrow(t, r, fixture.Name)

	// This branch's event promises a retry once the claim binds, and until this timer
	// existed that promise was false: binding is the PV controller's work and it
	// writes the PVC, which is neither watched nor cached here.
	if result.RequeueAfter <= 0 {
		t.Fatalf("Reconcile returned %+v: the event promises a retry once the PVC binds, but a "+
			"bind writes the PVC, which this reconciler neither watches nor caches", result)
	}

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d while the PVC was not yet Bound",
			before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared while the PVC was not yet Bound")
	}

	afterPVC := getPVC(t, testNamespace, testClaimName)
	if !afterPVC.Spec.Resources.Requests.Storage().Equal(*beforePVC.Spec.Resources.Requests.Storage()) {
		t.Fatalf("PVC request changed from %s to %s while it was not yet Bound",
			beforePVC.Spec.Resources.Requests.Storage(), afterPVC.Spec.Resources.Requests.Storage())
	}

	events := drainEvents(recorder)
	if !containsSubstring(events, "not Bound") && !containsSubstring(events, "not yet Bound") {
		t.Fatalf("no event named the unbound claim as the reason; events = %v", events)
	}
}

// The ordering proof: the PVC patch precedes the spec write, so a failure between
// the two leaves the PVC grown and the volume not yet — benign and retryable, where
// the reverse leaves a volume enforcing at a size its PVC does not reflect.
func TestGrowToActualLeavesTheVolumeSpecUntouchedWhenThePVCPatchFails(t *testing.T) {
	requireEnvtest(t)
	fixtureNodeAndPool(t)
	createStorageClass(t, classAllowingExpansion(true))
	createPVC(t, 20*oneGiB)

	fixture := withClaim(needsGrowingVolume(testVolumeName(t)))
	before := createVolume(t, fixture)
	beforePVC := getPVC(t, testNamespace, testClaimName)

	r, _ := envReconciler(t)
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{NamespacedName: client.ObjectKey{Name: fixture.Name}}); err == nil {
		t.Fatal("Reconcile succeeded; want an error from the apiserver refusing to shrink the " +
			"PVC's request -- the fixture premise is that the PVC's own existing request (20GiB) " +
			"already exceeds this grow's computed target")
	}

	after := getVolume(t, fixture.Name)
	if after.Spec.RequestedBytes != before.Spec.RequestedBytes {
		t.Fatalf("requestedBytes changed from %d to %d despite the failed PVC patch", before.Spec.RequestedBytes, after.Spec.RequestedBytes)
	}
	if _, present := after.Labels[enforcement.Label]; !present {
		t.Fatal("enforcement label was cleared even though the PVC patch failed")
	}

	afterPVC := getPVC(t, testNamespace, testClaimName)
	if !afterPVC.Spec.Resources.Requests.Storage().Equal(*beforePVC.Spec.Resources.Requests.Storage()) {
		t.Fatalf("PVC request changed from %s to %s despite the patch failing",
			beforePVC.Spec.Resources.Requests.Storage(), afterPVC.Spec.Resources.Requests.Storage())
	}
}
