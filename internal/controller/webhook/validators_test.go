// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

func testVolume(name, pool string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "worker-01", PoolName: pool, Path: "/opt/local-volume/" + name,
		},
	}
}

func testPV(name string, phase corev1.PersistentVolumePhase) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.PersistentVolumeStatus{Phase: phase},
	}
}

// testPVEarmarked returns a PV mid-sync: external-provisioner has already
// set spec.claimRef, but kube-controller-manager has not yet bound it, so
// the PV reads as Pending with a claimRef attached.
func testPVEarmarked(name string) *corev1.PersistentVolume {
	pv := testPV(name, corev1.VolumePending)
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: "default", Name: "some-pvc"}
	return pv
}

// testPVEarmarkedButDeleting is the same PV, except its own deletion is
// already underway. A phase that will never advance to Bound must not
// block a deletion that is already happening.
func testPVEarmarkedButDeleting(name string) *corev1.PersistentVolume {
	pv := testPVEarmarked(name)
	now := metav1.Now()
	pv.DeletionTimestamp = &now
	pv.Finalizers = []string{"kubernetes.io/pv-protection"}
	return pv
}

// The delete guard's table: all four states plus the two phases it omits, plus
// Pending's own earmarked rows. Pending is denied when it
// already carries a claimRef (about to become Bound) and allowed when it
// does not (an unclaimed, pre-provisioned PV).
func TestLocalVolumeDeleteGuardFollowsThePVPhase(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pv         *corev1.PersistentVolume
		wantRefuse bool
	}{
		{"Bound is in use", testPV("pvc-1", corev1.VolumeBound), true},
		{"Available was deliberately prepared for rebinding", testPV("pvc-1", corev1.VolumeAvailable), true},
		{"Released is retained, or mid-DeleteVolume", testPV("pvc-1", corev1.VolumeReleased), false},
		{"Failed reclamation is exactly what an admin cleans up", testPV("pvc-1", corev1.VolumeFailed), false},
		{"Pending with no claimRef is not yet in use: an unclaimed pre-provisioned PV", testPV("pvc-1", corev1.VolumePending), false},
		{"absent: nothing remains but our own record", nil, false},
		{"Pending already earmarked by a claimRef: on its way to Bound", testPVEarmarked("pvc-1"), true},
		{"Pending, earmarked, but the PV's own deletion is already underway", testPVEarmarkedButDeleting("pvc-1"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{}
			if tc.pv != nil {
				objs = append(objs, tc.pv)
			}
			v := &LocalVolumeValidator{Reader: newFakeClient(t, objs...)}

			_, err := v.ValidateDelete(context.Background(), testVolume("pvc-1", "default"))
			if tc.wantRefuse && err == nil {
				t.Fatal("deletion was allowed while the PV is in use")
			}
			if !tc.wantRefuse && err != nil {
				t.Fatalf("deletion was refused: %v", err)
			}
			if tc.wantRefuse && !strings.Contains(err.Error(), "pvc-1") {
				t.Errorf("the refusal does not name the volume: %v", err)
			}
		})
	}
}

// The PV is found by NAME, because CreateVolume names the CR from the CSI
// volume name (internal/controller/csi/create.go) and external-provisioner uses that same
// string for the PV. A validator that scanned for spec.csi.volumeHandle
// would work too but would be O(all PVs) on every deletion.
func TestLocalVolumeDeleteGuardIgnoresAnUnrelatedPV(t *testing.T) {
	v := &LocalVolumeValidator{Reader: newFakeClient(t, testPV("pvc-somebody-else", corev1.VolumeBound))}
	if _, err := v.ValidateDelete(context.Background(), testVolume("pvc-1", "default")); err != nil {
		t.Fatalf("a Bound PV with an unrelated name blocked the deletion: %v", err)
	}
}

// TestDeleteIsRefusedWhileASwapIsInFlight closes the window the swap opens.
// The guard resolves the PV by name and reads NotFound as ALLOW,
// which is correct for its original population -- "nothing remains but our
// own record".
func TestDeleteIsRefusedWhileASwapIsInFlight(t *testing.T) {
	volume := testVolume("pvc-swapping", "default")
	volume.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt: metav1.Now(),
		Claim:       &v1alpha1.ClaimSnapshot{Namespace: "prod", Name: "data-postgres-0", UID: "captured-claim"},
	}

	v := &LocalVolumeValidator{Reader: newFakeClient(t)}
	_, err := v.ValidateDelete(context.Background(), volume)
	if err == nil {
		t.Fatal("delete was allowed while a swap was in flight and no PV existed; the node-cleanup finalizer would then rm -rf live tenant data")
	}
}

// TestDeleteIsAllowedOnceTheSwapHasCompleted is the mirror image, and it
// matters as much: a COMPLETED swap must not deadlock ordinary deletion
// forever. The denied set (see TestLocalVolumeDeleteGuardFollowsThePVPhase's
// doc comment) is enumerated rather than the allowed set precisely so an
// unanticipated state allows rather than deadlocks, and spec.swap staying
// non-nil after completion is exactly such a state.
func TestDeleteIsAllowedOnceTheSwapHasCompleted(t *testing.T) {
	volume := testVolume("pvc-swapped", "default")
	completed := metav1.Now()
	volume.Spec.Swap = &v1alpha1.SwapSpec{RequestedAt: metav1.Now(), CompletedAt: &completed}

	v := &LocalVolumeValidator{Reader: newFakeClient(t)}
	if _, err := v.ValidateDelete(context.Background(), volume); err != nil {
		t.Fatalf("delete was refused on a completed swap: %v -- the denied set is enumerated rather than the allowed set precisely so an unanticipated state allows rather than deadlocks", err)
	}
}

// The fail-closed branch (an unreadable PV must not become an allowed
// delete) has no other test: nothing above ever makes Get fail with
// something other than NotFound, so flipping that branch to
// "return nil, nil" would pass every other test in this file. This
// builds its own scheme and interceptor, following the pattern in
// certs_test.go's TestEnsureCertSecretAdoptsTheWinnersBundleOnAlreadyExists,
// because newFakeClient does not expose interceptor hooks.
func TestLocalVolumeDeleteGuardFailsClosedOnAnUnreadablePV(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok {
				return errors.New("etcd is unavailable")
			}
			return cl.Get(ctx, k, obj, opts...)
		},
	}).Build()

	v := &LocalVolumeValidator{Reader: c}
	if _, err := v.ValidateDelete(context.Background(), testVolume("pvc-1", "default")); err == nil {
		t.Fatal("deletion was allowed despite an unreadable PV")
	}
}

// Deleting a pool leaves its volumes unmanageable -- no capacity
// accounting, no quota mode, no reclamation path -- while the data sits
// on a disk nothing is watching.
func TestPoolDeleteIsRefusedWhileVolumesReferenceIt(t *testing.T) {
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	v := &PoolValidator{Reader: newFakeClient(t,
		pool, testVolume("pvc-1", "default"), testVolume("pvc-2", "other"))}

	_, err := v.ValidateDelete(context.Background(), pool)
	if err == nil {
		t.Fatal("a pool with a referencing volume was allowed to be deleted")
	}
	if !strings.Contains(err.Error(), "pvc-1") {
		t.Errorf("the refusal does not name a blocking volume: %v", err)
	}
	// pvc-2 belongs to another pool. Naming it would send an operator to
	// delete the wrong thing.
	if strings.Contains(err.Error(), "pvc-2") {
		t.Errorf("the refusal names a volume from a different pool: %v", err)
	}
}

// The test above seeds exactly one blocking volume, so the truncation
// branch (len(blocking) > 1) never executes there: a message that
// name-joins every blocking volume unbounded would pass it. This seeds a
// third volume -- pvc-3, also in "default" -- so two volumes block the
// same pool and the "N more" branch actually runs.
func TestPoolDeleteMessageTruncatesMultipleBlockingVolumes(t *testing.T) {
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	v := &PoolValidator{Reader: newFakeClient(t, pool,
		testVolume("pvc-1", "default"), testVolume("pvc-2", "other"), testVolume("pvc-3", "default"))}

	_, err := v.ValidateDelete(context.Background(), pool)
	if err == nil {
		t.Fatal("a pool with referencing volumes was allowed to be deleted")
	}
	if !strings.Contains(err.Error(), "and 1 more") {
		t.Errorf("the refusal does not truncate multiple blocking volumes: %v", err)
	}
	if strings.Contains(err.Error(), "pvc-3") {
		t.Errorf("the refusal names a volume beyond the first: %v", err)
	}
}

func TestPoolDeleteIsAllowedWhenNoVolumeReferencesIt(t *testing.T) {
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	v := &PoolValidator{Reader: newFakeClient(t, pool, testVolume("pvc-2", "other"))}
	if _, err := v.ValidateDelete(context.Background(), pool); err != nil {
		t.Fatalf("an unreferenced pool was refused: %v", err)
	}
}

func poolAt(name, path string, selector map[string]string) *v1alpha1.LocalVolumePool {
	return &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: path, NodeSelector: selector},
	}
}

// Two pools on the same node whose paths nest would double-count
// capacity, confuse filesystemID deduplication, and mix project ID
// accounting across what the operator believes are separate budgets.
func TestPoolCreateRejectsNestingAgainstAnOverlappingPool(t *testing.T) {
	for _, tc := range []struct {
		name       string
		existing   *v1alpha1.LocalVolumePool
		candidate  *v1alpha1.LocalVolumePool
		wantRefuse bool
	}{
		{"nested under an existing pool, selectors overlap",
			poolAt("outer", "/data", nil), poolAt("inner", "/data/fast", nil), true},
		{"an existing pool nested under the candidate",
			poolAt("inner", "/data/fast", nil), poolAt("outer", "/data", nil), true},
		{"same path",
			poolAt("a", "/data", nil), poolAt("b", "/data", nil), true},
		{"nested but the selectors are disjoint, so no node hosts both",
			poolAt("outer", "/data", map[string]string{"disk": "hdd"}),
			poolAt("inner", "/data/fast", map[string]string{"disk": "nvme"}), false},
		{"overlapping selectors but paths do not nest",
			poolAt("a", "/data", nil), poolAt("b", "/opt/local-volume", nil), false},
		{"shared prefix that is not a path boundary",
			poolAt("a", "/data", nil), poolAt("b", "/database", nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &PoolValidator{Reader: newFakeClient(t, tc.existing)}
			_, err := v.ValidateCreate(context.Background(), tc.candidate)
			if tc.wantRefuse && err == nil {
				t.Fatal("a nesting pool was accepted")
			}
			if !tc.wantRefuse && err != nil {
				t.Fatalf("a legitimate pool was refused: %v", err)
			}
			if tc.wantRefuse && !strings.Contains(err.Error(), tc.existing.Name) {
				t.Errorf("the refusal does not name the pool it collides with: %v", err)
			}
		})
	}
}

// A pool must not collide with ITSELF on update. spec.path is immutable
// (CEL), but nodeSelector is not -- so an update that widens the selector
// is a real way to create an overlap, and it must be checked while
// excluding the object being updated from its own comparison.
func TestPoolUpdateExcludesItselfButSeesOthers(t *testing.T) {
	existing := poolAt("default", "/data", map[string]string{"disk": "nvme"})

	t.Run("widening its own selector alone is fine", func(t *testing.T) {
		v := &PoolValidator{Reader: newFakeClient(t, existing)}
		updated := poolAt("default", "/data", nil)
		if _, err := v.ValidateUpdate(context.Background(), existing, updated); err != nil {
			t.Fatalf("a pool collided with itself: %v", err)
		}
	})

	t.Run("widening into a previously disjoint neighbour is refused", func(t *testing.T) {
		neighbour := poolAt("fast", "/data/fast", map[string]string{"disk": "hdd"})
		v := &PoolValidator{Reader: newFakeClient(t, existing, neighbour)}
		// Dropping the selector makes this pool select every node,
		// including the ones "fast" nests inside.
		updated := poolAt("default", "/data", nil)
		if _, err := v.ValidateUpdate(context.Background(), existing, updated); err == nil {
			t.Fatal("widening a selector into a nesting neighbour was accepted")
		}
	})
}

// adoptedVolume builds a LocalVolume at a given provenance and quota
// mode. The two fields default to Native/Enforce in the CRD, so both are
// set explicitly here: a table row that relied on a default would be
// asserting the default, not the transition.
func volumeAt(name string, provenance v1alpha1.Provenance, mode v1alpha1.QuotaMode) *v1alpha1.LocalVolume {
	v := testVolume(name, "default")
	v.Spec.Provenance = provenance
	v.Spec.QuotaMode = mode
	return v
}

// TestValidateUpdateRefusesEnforcingAnAdoptedVolume covers ValidateUpdate's
// permanent shape: which updates even REACH the
// usage evaluator, not what the evaluator then decides. Every fixture here
// leaves status untouched, so a row this table calls "refused" is refused
// by RefusalUsageUnknown (enforcement.Evaluate never having anything to
// judge) -- the transition-DETECTION logic under test is unchanged by the
// blanket-refusal-to-evaluator rewrite, so it still discriminates the same
// rows the same way.
func TestValidateUpdateRefusesEnforcingAnAdoptedVolume(t *testing.T) {
	for _, tc := range []struct {
		name       string
		provenance v1alpha1.Provenance
		// newProvenance is the provenance of the NEW object when the
		// update changes it. Empty means unchanged, which is every row
		// that predates the CEL immutability rule: spec.provenance carried
		// no immutability rule of any kind at the time, so nothing had
		// ever asked what happens when a single patch moves it.
		newProvenance v1alpha1.Provenance
		oldMode       v1alpha1.QuotaMode
		newMode       v1alpha1.QuotaMode
		wantErr       bool
		catches       string
	}{
		{
			name:       "adopted Account to Enforce is refused",
			provenance: v1alpha1.ProvenanceAdopted,
			oldMode:    v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeEnforce,
			wantErr: true,
			catches: "no guard at all -- the one-command route to ENOSPC on live " +
				"migrated data",
		},
		{
			name:       "adopted Account to Account is allowed",
			provenance: v1alpha1.ProvenanceAdopted,
			oldMode:    v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeAccount,
			wantErr: false,
			catches: "a guard keyed on provenance alone, which would block the node " +
				"agent's finalizer and label updates on every adopted volume",
		},
		{
			name:       "adopted already-Enforce staying Enforce is allowed",
			provenance: v1alpha1.ProvenanceAdopted,
			oldMode:    v1alpha1.QuotaModeEnforce, newMode: v1alpha1.QuotaModeEnforce,
			wantErr: false,
			catches: "a guard keyed on the NEW value alone. Such a volume is already " +
				"enforcing; refusing every subsequent update to it would wedge its " +
				"finalizer removal and make the volume undeletable",
		},
		{
			name:       "native Account to Enforce is allowed",
			provenance: v1alpha1.ProvenanceNative,
			oldMode:    v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeEnforce,
			wantErr: false,
			catches: "a guard ignoring provenance. The hazard is specific to " +
				"volumes that were never constrained before; a native volume " +
				"started empty",
		},
		{
			name:       "adopted Enforce back to Account is allowed",
			provenance: v1alpha1.ProvenanceAdopted,
			oldMode:    v1alpha1.QuotaModeEnforce, newMode: v1alpha1.QuotaModeAccount,
			wantErr: false,
			catches: "a guard blocking BOTH directions. Relaxing enforcement is the " +
				"remedy an operator reaches for when the landmine has already " +
				"gone off, and blocking it would trap them",
		},
		{
			name:       "adopted flipped to Native in the same patch as Account to Enforce is refused",
			provenance: v1alpha1.ProvenanceAdopted, newProvenance: v1alpha1.ProvenanceNative,
			oldMode: v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeEnforce,
			wantErr: true,
			catches: "checking the new provenance: a single patch can set Native and Enforce together",
		},
		{
			name:       "native flipped to Adopted in the same patch as Account to Enforce is refused",
			provenance: v1alpha1.ProvenanceNative, newProvenance: v1alpha1.ProvenanceAdopted,
			oldMode: v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeEnforce,
			wantErr: true,
			catches: "a guard keyed on oldVolume.Spec.Provenance alone -- the mirror " +
				"image of the row above, and the reason the guard reads EITHER side. " +
				"This patch lands an Adopted volume directly in Enforce",
		},
		{
			name:       "flipping provenance alone is not this guard's business",
			provenance: v1alpha1.ProvenanceAdopted, newProvenance: v1alpha1.ProvenanceNative,
			oldMode: v1alpha1.QuotaModeAccount, newMode: v1alpha1.QuotaModeAccount,
			wantErr: false,
			catches: "a guard that refuses on provenance without also requiring the " +
				"quotaMode transition -- it would block the node agent's finalizer " +
				"and label writes. What refuses this update is the CEL rule on " +
				"spec.provenance (self == oldSelf), at the apiserver, and that " +
				"matters: without it the two-step form -- flip provenance, then flip " +
				"quotaMode -- defeats any admission guard that can only see one " +
				"update at a time. test/api and test/webhook cover " +
				"that layer; this row only pins that the WEBHOOK stays out of it",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Reader is unused by ValidateUpdate: the decision is taken
			// entirely from the two objects in hand, which is why this
			// guard cannot be defeated by a stale cache the way a cached read
			// worries about for ValidateDelete.
			v := &LocalVolumeValidator{Reader: newFakeClient(t)}

			newProvenance := tc.newProvenance
			if newProvenance == "" {
				newProvenance = tc.provenance
			}
			oldVolume := volumeAt("pvc-1", tc.provenance, tc.oldMode)
			newVolume := volumeAt("pvc-1", newProvenance, tc.newMode)

			_, err := v.ValidateUpdate(context.Background(), oldVolume, newVolume)
			if tc.wantErr && err == nil {
				t.Fatalf("the update was allowed; this row catches %s", tc.catches)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("the update was refused (%v); this row catches %s", err, tc.catches)
			}
			if !tc.wantErr {
				return
			}
			// Every fixture here leaves status untouched, so
			// enforcement.Evaluate always lands on RefusalUsageUnknown --
			// asserting against the SHARED evaluator's own Message(), rather
			// than a hardcoded substring, is what proves this refusal
			// actually came from enforcement.Evaluate and not from some
			// ValidateUpdate-local string that happens to also return
			// non-nil.
			wantVerdict := enforcement.Evaluate(
				enforcement.UsageFromStatus(newVolume), enforcement.LimitsFor(newVolume))
			if !strings.Contains(err.Error(), wantVerdict.Message()) {
				t.Errorf("the refusal %q does not carry the shared evaluator's message %q",
					err, wantVerdict.Message())
			}
			if !strings.Contains(err.Error(), "pvc-1") {
				t.Errorf("the refusal does not name the volume: %v", err)
			}
		})
	}
}

// TestValidateUpdateBoundaryVolumeSittingExactlyOnItsRequestIsAllowed
// closes the gap the shared-evaluator mutation exposed:
// TestValidateUpdateRefusesEnforcingAnAdoptedVolume's own refusal-message
// assertion (`wantVerdict:= enforcement.Evaluate(...)`, above) computes
// its expected value by calling the very function under test, and every
// row in that table leaves status untouched -- so it is refused by
// RefusalUsageUnknown before either comparison in Evaluate is ever
// reached, and cannot observe a change to the boundary at all. Measured:
// internal/policy/enforcement's own boundary case, internal/node/agent's, and
// cmd/lv-preflight's both failed when Evaluate's block comparison was
// mutated to admit at the boundary instead of refuse it (`case
// verdict.ShortfallBytes > 0:` -> `case usage.Bytes >= want.Bytes:`);
// this package's only comparable test did not.
//
// Both rows here assert a LITERAL expected outcome -- err == nil, or a
// hardcoded message substring with the shortfall spelled out as a
// number -- never one computed by calling enforcement.Evaluate or
// Verdict.Message() itself, so a mutation to Evaluate's own comparison
// has something in THIS package that can catch it.
//
// A volume sitting EXACTLY on its request must be ADMITTED:
// internal/policy/enforcement/evaluate.go's own doc comment states the
// comparisons are strictly greater-than because bhard is a limit AT
// WHICH the volume is legal, and refusing at equality would make a
// volume that fits today permanently un-enforceable. One byte over must
// be REFUSED, with the shortfall named. Both rows set a real project ID
// and phase Ready (the fixture-trap shape that taught this
// branch to check for) so Evaluate reaches the byte comparison at all,
// and InodesUsed well under InodeLimit so only the byte axis is in play.
func TestValidateUpdateBoundaryVolumeSittingExactlyOnItsRequestIsAllowed(t *testing.T) {
	const requestedBytes int64 = 1 << 30 // 1Gi
	const inodeLimit int64 = 1000

	for _, tc := range []struct {
		name        string
		usedBytes   int64
		wantErr     bool
		wantMessage string // literal substring, checked only when wantErr
	}{
		{
			name:      "exactly on the byte request is ALLOWED",
			usedBytes: requestedBytes,
			wantErr:   false,
		},
		{
			name:      "one byte over the byte request is REFUSED",
			usedBytes: requestedBytes + 1,
			wantErr:   true,
			wantMessage: "the volume holds 1 bytes more than spec.requestedBytes, so " +
				"enforcing would return ENOSPC on live data",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &LocalVolumeValidator{Reader: newFakeClient(t)}

			oldVolume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)
			oldVolume.Spec.RequestedBytes = requestedBytes

			newVolume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)
			newVolume.Spec.RequestedBytes = requestedBytes
			newVolume.Status = v1alpha1.LocalVolumeStatus{
				Phase:      v1alpha1.VolumePhaseReady,
				ProjectID:  4242,
				InodeLimit: inodeLimit,
				UsedBytes:  tc.usedBytes,
				InodesUsed: 10, // well under inodeLimit -- isolates the byte axis
			}

			_, err := v.ValidateUpdate(context.Background(), oldVolume, newVolume)

			if !tc.wantErr {
				if err != nil {
					t.Fatalf("the update was refused (%v); a volume sitting EXACTLY on its "+
						"request is legal under bhard and must be admitted", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the update was allowed; want refused (one byte over the request)")
			}
			if !strings.Contains(err.Error(), tc.wantMessage) {
				t.Fatalf("refusal %q does not contain the literal expected message %q",
					err, tc.wantMessage)
			}
			if !strings.Contains(err.Error(), "pvc-1") {
				t.Errorf("the refusal does not name the volume: %v", err)
			}
		})
	}
}

func TestValidateUpdateForceOverridesTheShortfallOnly(t *testing.T) {
	const requestedBytes int64 = 1 << 30 // 1Gi
	const inodeLimit int64 = 1000

	forced := map[string]string{enforcement.Label: string(enforcement.PolicyForce)}

	for _, tc := range []struct {
		name       string
		labels     map[string]string
		phase      v1alpha1.VolumePhase
		projectID  uint32
		usedBytes  int64
		inodesUsed int64
		wantErr    bool
		wantIn     string // literal substring, checked only when wantErr
		catches    string
	}{
		{
			name:   "Force still overrides a byte shortfall on a Ready volume",
			labels: forced, phase: v1alpha1.VolumePhaseReady, projectID: 4242,
			usedBytes: requestedBytes * 2, inodesUsed: 10,
			wantErr: false,
			catches: "a fix that scoped Force by deleting it. This is the " +
				"documented, data-affecting override on the one axis an operator " +
				"can actually be informed about",
		},
		{
			name:   "Force does NOT override an incomplete walk",
			labels: forced, phase: v1alpha1.VolumePhaseStamping, projectID: 4242,
			usedBytes: 1 << 20, inodesUsed: 10, // both fit, comfortably
			wantErr: true,
			wantIn:  "not in phase Ready",
			catches: "bypassing walk completion: usage fits only because unstamped bytes are not yet accounted",
		},
		{
			name:   "Force does NOT override a volume no node has reconciled",
			labels: forced, phase: "", projectID: 0,
			usedBytes: 0, inodesUsed: 0,
			wantErr: true,
			wantIn:  "no node agent has reported usage",
			catches: "the same hole with even less to go on: a zeroed status reads " +
				"as 'uses nothing', which is the most dangerous possible misreading",
		},
		{
			name:   "Force does NOT override a volume knocked back to Pending",
			labels: forced, phase: v1alpha1.VolumePhasePending, projectID: 4242,
			usedBytes: 1 << 20, inodesUsed: 10, // both fit, comfortably
			wantErr: true,
			wantIn:  "not in phase Ready",
			catches: "an implementation that special-cases Stamping instead of asking " +
				"the shared evaluator. Pending is the COMMON non-final phase, not a " +
				"corner one -- fault() writes it on every recoverable error, and a " +
				"volume that re-enters provisioning from Pending re-walks its whole " +
				"tree, so its numbers are exactly as partial as a Stamping volume's",
		},
		{
			name:   "an unforced volume with fitting usage is still admitted",
			labels: nil, phase: v1alpha1.VolumePhaseReady, projectID: 4242,
			usedBytes: 1 << 20, inodesUsed: 10,
			wantErr: false,
			catches: "a fix that refuses everything. Without this row the four above " +
				"are all satisfied by a guard that never admits anything at all",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &LocalVolumeValidator{Reader: newFakeClient(t)}

			oldVolume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)
			oldVolume.Spec.RequestedBytes = requestedBytes

			newVolume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)
			newVolume.Spec.RequestedBytes = requestedBytes
			newVolume.Labels = tc.labels
			newVolume.Status = v1alpha1.LocalVolumeStatus{
				Phase:      tc.phase,
				ProjectID:  tc.projectID,
				InodeLimit: inodeLimit,
				UsedBytes:  tc.usedBytes,
				InodesUsed: tc.inodesUsed,
			}

			_, err := v.ValidateUpdate(context.Background(), oldVolume, newVolume)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("the transition was refused (%v); this row catches %s", err, tc.catches)
				}
				return
			}
			if err == nil {
				t.Fatalf("the transition was ADMITTED; this row catches %s", tc.catches)
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Fatalf("refusal %q does not contain %q, so it is not the refusal this row "+
					"is about; catches %s", err, tc.wantIn, tc.catches)
			}
			// The operator set the documented override and was refused
			// anyway. Saying which half of the rule did not apply is the
			// difference between "the label does not do that" and a
			// silent no-op they will read as a typo.
			if !strings.Contains(err.Error(), "does NOT override this") {
				t.Errorf("the refusal does not tell an operator holding a %s=%s label why it "+
					"did not help: %v", enforcement.Label, enforcement.PolicyForce, err)
			}
		})
	}
}

// TestValidateCreateRefusesAdoptedEnforce is ValidateCreate's own table,
// unit-level. There is no usage-comparison half here the way there is for
// ValidateUpdate: nothing has been measured yet on an object that does not
// exist, so this rule is a static shape check, not a call into
// enforcement.Evaluate.
func TestValidateCreateRefusesAdoptedEnforce(t *testing.T) {
	forced := map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	// Deliberately wrong case: PolicyFor is documented as case-sensitive,
	// so this must refuse just like any other unrecognised value.
	unrecognised := map[string]string{enforcement.Label: "growtoactual"}

	for _, tc := range []struct {
		name       string
		provenance v1alpha1.Provenance
		mode       v1alpha1.QuotaMode
		labels     map[string]string
		wantErr    bool
		catches    string
	}{
		{
			name: "adopted enforce with no labels is refused", provenance: v1alpha1.ProvenanceAdopted,
			mode: v1alpha1.QuotaModeEnforce, wantErr: true,
			catches: "no guard at all -- a CREATE straight into Enforce would apply bhard " +
				"against a tree nobody has measured",
		},
		{
			name: "adopted enforce with Force is allowed", provenance: v1alpha1.ProvenanceAdopted,
			mode: v1alpha1.QuotaModeEnforce, labels: forced, wantErr: false,
			catches: "a guard ignoring the Force override, which would make restoring a " +
				"backup of an already-enforcing adopted volume impossible",
		},
		{
			name: "native enforce is untouched", provenance: v1alpha1.ProvenanceNative,
			mode: v1alpha1.QuotaModeEnforce, wantErr: false,
			catches: "a guard keyed on quotaMode alone, which is CreateVolume's entire ordinary " +
				"path and would stop all provisioning",
		},
		{
			name: "adopted account is untouched", provenance: v1alpha1.ProvenanceAdopted,
			mode: v1alpha1.QuotaModeAccount, wantErr: false,
			catches: "a guard keyed on provenance alone, which would refuse adoption's own CREATE",
		},
		{
			name:       "an unrecognised policy label refuses even a shape this guard is otherwise silent on",
			provenance: v1alpha1.ProvenanceNative, mode: v1alpha1.QuotaModeAccount,
			labels: unrecognised, wantErr: true,
			catches: "a guard that only calls PolicyFor once a volume is already Adopted+Enforce, " +
				"which would let an operator's typo through silently on every other CREATE",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &LocalVolumeValidator{Reader: newFakeClient(t)}
			volume := volumeAt("pvc-1", tc.provenance, tc.mode)
			volume.Labels = tc.labels

			_, err := v.ValidateCreate(context.Background(), volume)
			if tc.wantErr && err == nil {
				t.Fatalf("the CREATE was allowed; this row catches %s", tc.catches)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("the CREATE was refused (%v); this row catches %s", err, tc.catches)
			}
		})
	}
}

// The refusal must name both ways forward: Account and Force.
func TestValidateCreateMessageNamesAccountAndForce(t *testing.T) {
	v := &LocalVolumeValidator{Reader: newFakeClient(t)}
	volume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)

	_, err := v.ValidateCreate(context.Background(), volume)
	if err == nil {
		t.Fatal("CREATE of Adopted+Enforce was allowed")
	}
	if !strings.Contains(err.Error(), "Account") {
		t.Errorf("the refusal does not name Account mode as the remedy: %v", err)
	}
	if !strings.Contains(err.Error(), string(enforcement.PolicyForce)) {
		t.Errorf("the refusal does not name the Force override: %v", err)
	}
	if !strings.Contains(err.Error(), "pvc-1") {
		t.Errorf("the refusal does not name the volume: %v", err)
	}
}

// ValidateCreate's own type-assertion branch has no other coverage: the
// tables above only ever pass a LocalVolume. A wrong type reaching here
// means the webhook is registered against the wrong GVK, which must be an
// error and not a silent allow.
func TestValidateCreateRejectsANonLocalVolume(t *testing.T) {
	v := &LocalVolumeValidator{Reader: newFakeClient(t)}
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	if _, err := v.ValidateCreate(context.Background(), pool); err == nil {
		t.Error("a non-LocalVolume object was accepted")
	}
}

// The type assertions on both arguments have no other coverage: the table
// above only ever passes LocalVolumes, so replacing either `ok` branch
// with a bare `return nil, nil` would still pass every row. A wrong type
// reaching here means the webhook is registered against the wrong GVK,
// which must be an error and not a silent allow.
func TestValidateUpdateRejectsANonLocalVolume(t *testing.T) {
	v := &LocalVolumeValidator{Reader: newFakeClient(t)}
	volume := volumeAt("pvc-1", v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "default"}}

	if _, err := v.ValidateUpdate(context.Background(), pool, volume); err == nil {
		t.Error("a non-LocalVolume oldObj was accepted")
	}
	if _, err := v.ValidateUpdate(context.Background(), volume, pool); err == nil {
		t.Error("a non-LocalVolume newObj was accepted")
	}
}
