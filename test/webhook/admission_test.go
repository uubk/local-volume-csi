// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

func testVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         "worker-01",
			PoolName:       "default",
			Path:           "/opt/local-volume/" + name,
			RequestedBytes: 1 << 30,
		},
	}
}

// testPV builds a PV that would pass real apiserver validation: a bare {name} object
// is not enough against a real schema the way it is against a fake client. claimRef
// is nil for an unclaimed PV.
func testPV(name string, claimRef *corev1.ObjectReference) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			ClaimRef:                      claimRef,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       localcsi.DriverName,
					VolumeHandle: name,
				},
			},
		},
	}
}

// volumeAt is testVolume with provenance and quota mode written out. Both fields
// default in the CRD, so a test leaving either implicit would exercise the default
// rather than the state the guard reasons about.
func volumeAt(name string, provenance v1alpha1.Provenance, mode v1alpha1.QuotaMode) *v1alpha1.LocalVolume {
	v := testVolume(name)
	v.Spec.Provenance = provenance
	v.Spec.QuotaMode = mode
	return v
}

func testPool(name, path string, selector map[string]string) *v1alpha1.LocalVolumePool {
	return &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:           path,
			NodeSelector:   selector,
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 1, End: 100000},
		},
	}
}

// cleanupVolumeAndPV removes both objects unconditionally, regardless of what the
// test body's own delete attempt did. It strips the PV's finalizers first: envtest
// runs no kube-controller-manager, so a PV left to it sits forever in Terminating —
// which would then permanently refuse the LocalVolume's deletion for every later run.
func cleanupVolumeAndPV(name string) {
	cctx := context.Background()
	var pv corev1.PersistentVolume
	if err := k8sClient.Get(cctx, client.ObjectKey{Name: name}, &pv); err == nil {
		if len(pv.Finalizers) > 0 {
			pv.Finalizers = nil
			_ = k8sClient.Update(cctx, &pv)
		}
		_ = k8sClient.Delete(cctx, &pv)
	}
	_ = k8sClient.Delete(cctx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

// The unit-level delete-guard table replayed against a real apiserver. This is what
// proves the shipped `rules` actually match DELETE on localvolumes at all: a
// misspelled resource name, apiGroup or apiVersion would make every case here come
// back "allowed", including the ones that must be refused.
func TestLocalVolumeDeleteGuardThroughRealAPIServer(t *testing.T) {
	claimRef := &corev1.ObjectReference{Namespace: "default", Name: "some-pvc"}

	for i, tc := range []struct {
		name        string
		hasPV       bool
		phase       corev1.PersistentVolumePhase
		claimRef    *corev1.ObjectReference
		terminating bool
		wantRefuse  bool
	}{
		{"Bound is in use", true, corev1.VolumeBound, nil, false, true},
		{"Available was deliberately prepared for rebinding", true, corev1.VolumeAvailable, nil, false, true},
		{"Released is retained, or mid-DeleteVolume", true, corev1.VolumeReleased, nil, false, false},
		{"Failed reclamation is exactly what an admin cleans up", true, corev1.VolumeFailed, nil, false, false},
		{"Pending with no claimRef is not yet in use: an unclaimed pre-provisioned PV", true, corev1.VolumePending, nil, false, false},
		{"absent: nothing remains but our own record", false, "", nil, false, false},
		{"Pending already earmarked by a claimRef: on its way to Bound", true, corev1.VolumePending, claimRef, false, true},
		{"Pending, earmarked, but the PV's own deletion is already underway", true, corev1.VolumePending, claimRef, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("wh-delete-guard-%d", i)
			t.Cleanup(func() { cleanupVolumeAndPV(name) })

			vol := testVolume(name)
			if err := k8sClient.Create(ctx, vol); err != nil {
				t.Fatalf("creating LocalVolume %q: %v", name, err)
			}

			if tc.hasPV {
				pv := testPV(name, tc.claimRef)
				if tc.terminating {
					// A finalizer, so Delete sets deletionTimestamp without the object
					// vanishing — exactly what a real PV mid-deletion looks like.
					pv.Finalizers = []string{"kubernetes.io/pv-protection"}
				}
				if err := k8sClient.Create(ctx, pv); err != nil {
					t.Fatalf("creating PersistentVolume %q: %v", name, err)
				}
				pv.Status.Phase = tc.phase
				if err := k8sClient.Status().Update(ctx, pv); err != nil {
					t.Fatalf("setting PV phase to %q: %v", tc.phase, err)
				}
				if tc.terminating {
					if err := k8sClient.Delete(ctx, pv); err != nil {
						t.Fatalf("marking PV %q terminating: %v", name, err)
					}
					var check corev1.PersistentVolume
					if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &check); err != nil {
						t.Fatalf("re-fetching PV %q after marking it terminating: %v", name, err)
					}
					if check.DeletionTimestamp == nil {
						t.Fatalf("PV %q has no deletionTimestamp after Delete -- "+
							"this row needs a genuinely terminating PV to mean anything", name)
					}
				}
			}

			localVolumeCalls.deletes.Store(0)
			err := k8sClient.Delete(ctx, vol)

			if tc.wantRefuse && err == nil {
				t.Error("deletion was allowed while the PV is in use")
			}
			if !tc.wantRefuse && err != nil {
				t.Errorf("deletion was refused: %v", err)
			}
			if tc.wantRefuse && err != nil && !strings.Contains(err.Error(), name) {
				t.Errorf("the refusal does not name the volume: %v", err)
			}
			if got := localVolumeCalls.deletes.Load(); got == 0 {
				t.Error("ValidateDelete was never invoked -- the DELETE rule did not route this " +
					"request through admission at all, which makes this row's result meaningless")
			}
		})
	}
}

// Proves the swap row, checked ahead of the PV lookup, is actually wired into the
// live ValidatingWebhookConfiguration rather than merely correct in the unit table.
func TestSwapDeleteGuardThroughRealAPIServer(t *testing.T) {
	const inFlightName = "wh-swap-delete-inflight"
	t.Cleanup(func() { cleanupVolumeAndPV(inFlightName) })

	inFlight := testVolume(inFlightName)
	inFlight.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt: metav1.Now(),
		Claim:       &v1alpha1.ClaimSnapshot{Namespace: "prod", Name: "data-postgres-0", UID: "captured-claim"},
	}
	if err := k8sClient.Create(ctx, inFlight); err != nil {
		t.Fatalf("creating LocalVolume %q with an in-flight swap: %v", inFlightName, err)
	}

	localVolumeCalls.deletes.Store(0)
	err := k8sClient.Delete(ctx, inFlight)
	if err == nil {
		t.Error("delete was allowed while a swap was in flight and no PV existed; the node-cleanup " +
			"finalizer would then rm -rf live tenant data")
	}
	if err != nil && !strings.Contains(err.Error(), inFlightName) {
		t.Errorf("the refusal does not name the volume: %v", err)
	}
	if got := localVolumeCalls.deletes.Load(); got == 0 {
		t.Error("ValidateDelete was never invoked -- the DELETE rule did not route this request " +
			"through admission at all, which makes this row's result meaningless")
	}

	const completedName = "wh-swap-delete-completed"
	t.Cleanup(func() { cleanupVolumeAndPV(completedName) })

	completedAt := metav1.Now()
	completed := testVolume(completedName)
	completed.Spec.Swap = &v1alpha1.SwapSpec{RequestedAt: metav1.Now(), CompletedAt: &completedAt}
	if err := k8sClient.Create(ctx, completed); err != nil {
		t.Fatalf("creating LocalVolume %q with a completed swap: %v", completedName, err)
	}

	localVolumeCalls.deletes.Store(0)
	if err := k8sClient.Delete(ctx, completed); err != nil {
		t.Errorf("delete was refused on a completed swap: %v -- the denied set is enumerated rather "+
			"than the allowed set precisely so an unanticipated state allows rather than deadlocks", err)
	}
	if got := localVolumeCalls.deletes.Load(); got == 0 {
		t.Error("ValidateDelete was never invoked -- the DELETE rule did not route this request " +
			"through admission at all, which makes this row's result meaningless")
	}
}

// The highest-value test in this suite: finalizer removal by the node agent, and
// every other spec write it makes, is an UPDATE and must keep working.
func TestLocalVolumeUpdatePassesThroughUntouched(t *testing.T) {
	const name = "wh-update-passthrough"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	vol := volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)
	vol.Finalizers = []string{"localvolume.k8s.maxf.dev/test-finalizer"}
	if err := k8sClient.Create(ctx, vol); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	localVolumeCalls.updates.Store(0)

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching LocalVolume: %v", err)
	}
	latest.Finalizers = nil              // the node agent's finalizer removal
	latest.Spec.RequestedBytes = 2 << 30 // an ordinary mutable-field write, for good measure
	if err := k8sClient.Update(ctx, &latest); err != nil {
		t.Fatalf("an UPDATE (including a finalizer removal) on an ADOPTED volume was refused: "+
			"%v -- the adoption transition entry's rule refuses one transition, not every write "+
			"to the volumes it applies to; this must always pass", err)
	}

	if got := localVolumeCalls.updates.Load(); got != 1 {
		t.Errorf("ValidateUpdate was invoked %d time(s) for a plain UPDATE, want exactly 1: "+
			"0 means the adoption transition entry's rule no longer matches UPDATE and the "+
			"guard is dead; more than 1 means a second entry -- the DELETE rule, at "+
			"failurePolicy: Fail -- has been widened to UPDATE, putting every node-agent write "+
			"behind the webhook's availability", got)
	}

	var confirmed v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &confirmed); err != nil {
		t.Fatalf("re-fetching LocalVolume after update: %v", err)
	}
	if len(confirmed.Finalizers) != 0 {
		t.Errorf("finalizer removal did not persist: %+v", confirmed.Finalizers)
	}
}

// Pins two things at once: CREATE is scoped into the transition entry's rule, and a
// plain CREATE of a NATIVE volume is still admitted, because ValidateCreate only
// refuses an Adopted volume created directly into Enforce.
func TestLocalVolumeCreateIsInterceptedAndAdmitted(t *testing.T) {
	const name = "wh-create-intercepted-and-admitted"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	localVolumeCalls.creates.Store(0)

	if err := k8sClient.Create(ctx, testVolume(name)); err != nil {
		t.Fatalf("CREATE of a native LocalVolume was refused: %v", err)
	}

	if got := localVolumeCalls.creates.Load(); got != 1 {
		t.Errorf("ValidateCreate was invoked %d time(s) for a CREATE, want exactly 1: 0 means "+
			"the adoption transition entry's rule no longer scopes CREATE in and the chart change "+
			"regressed; more than 1 means some other path is double-dispatching the same request", got)
	}
}

// Confirms a rule naming "localvolumes" does not also match "localvolumes/status".
// If it did, every node-agent status write — continuous, not just at finalizer time
// — would go through the webhook: a performance and availability finding.
func TestLocalVolumeStatusUpdateIsNotIntercepted(t *testing.T) {
	const name = "wh-status-not-intercepted"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, testVolume(name)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	localVolumeCalls.updates.Store(0)

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching LocalVolume: %v", err)
	}
	latest.Status.Phase = v1alpha1.VolumePhaseReady
	if err := k8sClient.Status().Update(ctx, &latest); err != nil {
		t.Fatalf("a status-only update was refused: %v -- localvolumes/status must not be "+
			"caught by a rule naming localvolumes", err)
	}

	if got := localVolumeCalls.updates.Load(); got != 0 {
		t.Errorf("ValidateUpdate was invoked %d time(s) for a status-only update -- "+
			"localvolumes/status is being routed through the adoption transition entry's rule; every "+
			"node-agent status write would go through the webhook", got)
	}
}

// The unit-level transition-detection table replayed against a real apiserver: the
// unit test proves ValidateUpdate decides correctly, and only this proves the
// apiserver ever ASKS it, for BOTH provenances.
func TestAdoptionTransitionRoutingCoversNativeAndAdopted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		provenance v1alpha1.Provenance
		wantRefuse bool
	}{
		{"an adopted volume's Account to Enforce is refused", v1alpha1.ProvenanceAdopted, true},
		{"a native volume's Account to Enforce is allowed", v1alpha1.ProvenanceNative, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "wh-seam-" + strings.ToLower(string(tc.provenance))
			t.Cleanup(func() { cleanupVolumeAndPV(name) })

			if err := k8sClient.Create(ctx,
				volumeAt(name, tc.provenance, v1alpha1.QuotaModeAccount)); err != nil {
				t.Fatalf("creating LocalVolume: %v", err)
			}

			localVolumeCalls.updates.Store(0)

			var latest v1alpha1.LocalVolume
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
				t.Fatalf("re-fetching LocalVolume: %v", err)
			}
			latest.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
			err := k8sClient.Update(ctx, &latest)

			// BOTH rows, and the allowed one is why this is here rather than only on the
			// refused row: a refusal proves the guard ran, while an ALLOW is exactly what
			// a dead guard produces. Outcome-only assertions cannot tell a correct allow
			// from an absent check.
			if got := localVolumeCalls.updates.Load(); got != 1 {
				t.Errorf("ValidateUpdate was invoked %d time(s) for a %s volume's quotaMode "+
					"change, want exactly 1: 0 means the adoption transition entry's rule no longer matches "+
					"UPDATE and the guard is dead; more than 1 means a second entry also "+
					"matches", got, tc.provenance)
			}

			if !tc.wantRefuse {
				if err != nil {
					t.Fatalf("a %s volume's move to Enforce was refused: %v -- the hazard is "+
						"specific to volumes that were never constrained, and a native volume "+
						"started empty", tc.provenance, err)
				}
				return
			}
			if err == nil {
				t.Fatal("an adopted volume was moved from Account to Enforce through a real " +
					"apiserver -- one kubectl patch away from ENOSPC on live migrated data, " +
					"with the pool still showing free space")
			}
			// The operator sees this string and nothing else. Checked against the SHARED
			// evaluator's own Message() rather than a hardcoded substring, which is what
			// proves the refusal came from there rather than from some local string.
			wantMessage := enforcement.Verdict{Refusal: enforcement.RefusalUsageUnknown}.Message()
			if !strings.Contains(err.Error(), wantMessage) {
				t.Errorf("the apiserver's refusal %q does not carry RefusalUsageUnknown's message %q",
					err, wantMessage)
			}

			// And the refusal must not have been a mutation that silently
			// took effect anyway.
			var confirmed v1alpha1.LocalVolume
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &confirmed); err != nil {
				t.Fatalf("re-fetching LocalVolume after the refusal: %v", err)
			}
			if confirmed.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
				t.Errorf("quotaMode is %q after a refused update, want Account", confirmed.Spec.QuotaMode)
			}
		})
	}
}

// The status-subresource row for the object the transition entry is opinionated
// about: an ADOPTED volume in Account mode.
func TestAdoptionTransitionEntryDoesNotSeeStatusUpdates(t *testing.T) {
	const name = "wh-seam-status"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	adopted := volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)
	if err := k8sClient.Create(ctx, adopted); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	localVolumeCalls.updates.Store(0)

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching LocalVolume: %v", err)
	}
	latest.Status.Phase = v1alpha1.VolumePhaseReady
	if err := k8sClient.Status().Update(ctx, &latest); err != nil {
		t.Fatalf("a status-only update on an adopted volume was refused: %v", err)
	}

	if got := localVolumeCalls.updates.Load(); got != 0 {
		t.Errorf("ValidateUpdate was invoked %d time(s) for a status-only update -- the "+
			"adoption transition entry's rule names localvolumes, and it is matching "+
			"localvolumes/status too; every "+
			"node-agent status write on every adopted volume would go through the webhook", got)
	}
}

// TestPoolCreateNestingAcceptedAndRejected proves both directions of the
// pool CREATE guard route through a real apiserver: an overlapping,
// nesting pool is refused, and a disjoint one is accepted.
func TestPoolCreateNestingAcceptedAndRejected(t *testing.T) {
	outer := testPool("wh-pool-outer", "/wh-data", nil)
	if err := k8sClient.Create(ctx, outer); err != nil {
		t.Fatalf("creating the outer pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), outer) })

	t.Run("nested under an existing pool is rejected", func(t *testing.T) {
		inner := testPool("wh-pool-inner", "/wh-data/fast", nil)
		err := k8sClient.Create(ctx, inner)
		if err == nil {
			t.Error("a nesting pool was accepted")
			_ = k8sClient.Delete(context.Background(), inner)
			return
		}
		// A substring of PoolValidator's own message, not just "some error
		// occurred" -- an unrelated apiserver error (a bad field, a
		// timeout) would also make err != nil and must not pass this test.
		if !strings.Contains(err.Error(), "nests with pool") || !strings.Contains(err.Error(), outer.Name) {
			t.Errorf("rejection does not look like the nesting guard's own message: %v", err)
		}
	})

	t.Run("a disjoint pool is accepted", func(t *testing.T) {
		disjoint := testPool("wh-pool-disjoint", "/wh-other", nil)
		if err := k8sClient.Create(ctx, disjoint); err != nil {
			t.Fatalf("a legitimate, non-nesting pool was refused: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), disjoint) })
	})
}

// Proves the cross-object nesting check re-runs on UPDATE, not just CREATE: spec.path
// is CEL-immutable, but nodeSelector is not, so widening it into a previously
// disjoint neighbour is a genuine way to create an overlap after the fact.
func TestPoolUpdateWideningSelectorIntoNeighbourIsRejected(t *testing.T) {
	base := testPool("wh-pool-widen-base", "/wh-widen", map[string]string{"disk": "nvme"})
	if err := k8sClient.Create(ctx, base); err != nil {
		t.Fatalf("creating the base pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), base) })

	neighbour := testPool("wh-pool-widen-neighbour", "/wh-widen/fast", map[string]string{"disk": "hdd"})
	if err := k8sClient.Create(ctx, neighbour); err != nil {
		t.Fatalf("creating the neighbour pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), neighbour) })

	var latest v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: base.Name}, &latest); err != nil {
		t.Fatalf("re-fetching base pool: %v", err)
	}
	// Dropping the selector makes "base" select every node, including
	// whichever ones "neighbour" could land on.
	latest.Spec.NodeSelector = nil
	err := k8sClient.Update(ctx, &latest)
	if err == nil {
		t.Fatal("widening a selector into a nesting neighbour was accepted")
	}
	if !strings.Contains(err.Error(), "nests with pool") || !strings.Contains(err.Error(), neighbour.Name) {
		t.Errorf("rejection does not look like the nesting guard's own message: %v", err)
	}
}

// TestPoolDeleteRefusedWithReferencingVolumeAllowedWithout proves the pool
// DELETE guard's cross-object List actually runs against the real
// apiserver, in both directions.
func TestPoolDeleteRefusedWithReferencingVolumeAllowedWithout(t *testing.T) {
	pool := testPool("wh-pool-delete", "/wh-delete-pool", nil)
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("creating pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), pool) })

	volume := testVolume("wh-pool-delete-vol")
	volume.Spec.PoolName = pool.Name
	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating referencing volume: %v", err)
	}
	t.Cleanup(func() { cleanupVolumeAndPV(volume.Name) })

	err := k8sClient.Delete(ctx, pool)
	if err == nil {
		t.Fatal("a pool with a referencing volume was allowed to be deleted")
	}
	if !strings.Contains(err.Error(), "still reference it") || !strings.Contains(err.Error(), volume.Name) {
		t.Errorf("rejection does not look like the pool delete guard's own message: %v", err)
	}

	if err := k8sClient.Delete(ctx, volume); err != nil {
		t.Fatalf("deleting the referencing volume (which has no backing PV, so this must succeed): %v", err)
	}

	if err := k8sClient.Delete(ctx, pool); err != nil {
		t.Fatalf("an unreferenced pool was refused: %v", err)
	}
}

// Replays the single-patch provenance flip against the shipped stack: one patch
// setting provenance Native and quotaMode Enforce together, on an Adopted+Account
// volume. An earlier ValidateUpdate keyed on the new provenance alone, so by the time
// it looked the object was already Native and it allowed the patch.
func TestTheSinglePatchProvenanceFlipIsRefusedByCELImmutability(t *testing.T) {
	const name = "wh-single-patch-provenance-flip"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx,
		volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	localVolumeCalls.updates.Store(0)

	target := &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
	patch := `{"spec":{"provenance":"Native","quotaMode":"Enforce"}}`
	err := k8sClient.Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(patch)))
	if err == nil {
		t.Errorf("kubectl patch localvolume %s -p '%s' was ACCEPTED -- CEL's self == oldSelf "+
			"rule on spec.provenance is what stops this", name, patch)
	}

	// THE load-bearing assertion: it pins WHICH layer refused. CEL runs independent of
	// ValidateUpdate, so "the patch was refused" alone is compatible with the webhook
	// never having been asked — and measured, it never is.
	if got := localVolumeCalls.updates.Load(); got != 0 {
		t.Errorf("ValidateUpdate was invoked %d time(s) for a patch CEL should have refused before "+
			"the webhook was ever consulted, want exactly 0", got)
	}

	var confirmed v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &confirmed); err != nil {
		t.Fatalf("re-fetching LocalVolume after the patch: %v", err)
	}
	if confirmed.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Errorf("spec.provenance = %q after the patch, want Adopted -- a volume that no "+
			"longer records having been adopted is one this guard can no longer recognise",
			confirmed.Spec.Provenance)
	}
	if confirmed.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Errorf("spec.quotaMode = %q after the patch, want Account", confirmed.Spec.QuotaMode)
	}
}

// The other half: flipping spec.provenance on its own, quotaMode untouched, is step
// one of the two-step attack. It is refused by the same layer — CEL, not the webhook
// — and that is exactly why the webhook must have nothing to say about this row:
// refusing on provenance alone would block the node agent's finalizer and label
// writes on every adopted volume.
func TestProvenanceAloneIsRefusedByCELImmutability(t *testing.T) {
	const name = "wh-provenance-alone"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx,
		volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	localVolumeCalls.updates.Store(0)

	target := &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
	patch := `{"spec":{"provenance":"Native"}}`
	err := k8sClient.Patch(ctx, target, client.RawPatch(types.MergePatchType, []byte(patch)))
	if err == nil {
		t.Errorf("kubectl patch localvolume %s -p '%s' was ACCEPTED", name, patch)
	}

	// Same load-bearing check as the single-patch sibling test: pins that
	// CEL, not ValidateUpdate, is what refuses this -- an outcome-only
	// assertion cannot tell the two apart.
	if got := localVolumeCalls.updates.Load(); got != 0 {
		t.Errorf("ValidateUpdate was invoked %d time(s) for a patch CEL should have refused before "+
			"the webhook was ever consulted, want exactly 0", got)
	}

	var confirmed v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &confirmed); err != nil {
		t.Fatalf("re-fetching LocalVolume after the patch: %v", err)
	}
	if confirmed.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Errorf("spec.provenance = %q after the patch, want Adopted -- a volume that no "+
			"longer records having been adopted is one this guard can no longer recognise",
			confirmed.Spec.Provenance)
	}
	if confirmed.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Errorf("spec.quotaMode = %q after the patch, want Account", confirmed.Spec.QuotaMode)
	}
}

// The permanent guard's own rows, against the real apiserver.

const gib = int64(1) << 30

// setStatus re-fetches the named LocalVolume and writes status through the status
// SUBRESOURCE. Not a style choice: a real apiserver clears status on CREATE for any
// type with the subresource enabled, and a plain Update() never touches status
// either, so Status().Update() is the only write that lands.
func setStatus(t *testing.T, name string, mutate func(*v1alpha1.LocalVolume)) {
	t.Helper()
	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching %q to set status: %v", name, err)
	}
	mutate(&latest)
	if err := k8sClient.Status().Update(ctx, &latest); err != nil {
		t.Fatalf("writing status on %q: %v", name, err)
	}
}

// updateQuotaMode re-fetches the volume and patches ONLY spec.quotaMode — an ordinary
// spec-only write, so the stored status is carried through admission unchanged.
func updateQuotaMode(t *testing.T, name string, mode v1alpha1.QuotaMode) error {
	t.Helper()
	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching %q: %v", name, err)
	}
	latest.Spec.QuotaMode = mode
	return k8sClient.Update(ctx, &latest)
}

// CREATE Adopted+Enforce, no labels. Nothing in this codebase reaches this shape
// today, but a third-party client with `create` can, and the node would then apply
// bhard on the first pass over a tree it has not yet measured.
func TestCreateOfAdoptedEnforceIsRefused(t *testing.T) {
	const name = "wh-create-adopted-enforce-refused"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce))
	if err == nil {
		t.Fatal("CREATE of an Adopted+Enforce volume, with no enforcement label, was admitted -- " +
			"its tree has never been measured")
	}
	if !strings.Contains(err.Error(), "Account") {
		t.Errorf("the refusal does not name Account mode as the remedy: %v", err)
	}
	if !strings.Contains(err.Error(), string(enforcement.PolicyForce)) {
		t.Errorf("the refusal does not name the Force override: %v", err)
	}
}

// TestCreateOfAdoptedEnforceIsAllowedWithForce: the same
// shape as above, plus enforcement=Force, is admitted -- so restoring a
// backup of an already-enforcing adopted volume stays possible.
func TestCreateOfAdoptedEnforceIsAllowedWithForce(t *testing.T) {
	const name = "wh-create-adopted-enforce-forced"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	vol := volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)
	vol.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	if err := k8sClient.Create(ctx, vol); err != nil {
		t.Fatalf("CREATE of Adopted+Enforce with the Force label was refused: %v", err)
	}
}

// TestCreateOfNativeEnforceIsUntouched is CreateVolume's entire ordinary
// path. Refusing it would stop all provisioning.
func TestCreateOfNativeEnforceIsUntouched(t *testing.T) {
	const name = "wh-create-native-enforce"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceNative, v1alpha1.QuotaModeEnforce)); err != nil {
		t.Fatalf("CreateVolume's ordinary path -- a Native volume created in Enforce -- was "+
			"refused: %v -- this would stop all provisioning", err)
	}
}

// TestCreateOfAdoptedAccountIsUntouched is adoption's own CREATE path.
func TestCreateOfAdoptedAccountIsUntouched(t *testing.T) {
	const name = "wh-create-adopted-account"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("adoption's own CREATE path -- Adopted+Account -- was refused: %v", err)
	}
}

// Adopted+Account with status Ready, a real project ID and usedBytes over the
// request, patched to Enforce. Both the project ID and phase are set deliberately:
// without them this row would be refused by RefusalUsageUnknown regardless of whether
// the usage comparison exists.
func TestTransitionIsRefusedWhenUsageExceeds(t *testing.T) {
	const name = "wh-transition-usage-exceeds"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseReady
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 2 * gib // spec.RequestedBytes is 1 GiB (testVolume)
		v.Status.InodesUsed = 500
		v.Status.InodeLimit = 100_000
	})

	err := updateQuotaMode(t, name, v1alpha1.QuotaModeEnforce)
	if err == nil {
		t.Fatal("a transition was admitted while usedBytes (2 GiB) exceeds requestedBytes " +
			"(1 GiB) -- enforcing would ENOSPC on live data")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d", gib)) {
		t.Errorf("the refusal does not quote the shortfall (%d bytes): %v", gib, err)
	}
}

// Phase Stamping, usage WELL WITHIN the request on both axes: the numbers fit, so
// only the phase can be why this is refused. A fixture that also happened to be over
// could not tell "Stamping is refused" from "the usage comparison caught it".
func TestTransitionIsRefusedWhileStamping(t *testing.T) {
	const name = "wh-transition-stamping"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseStamping
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 100 << 20 // 100 MiB, well under the 1 GiB request
		v.Status.InodesUsed = 500
		v.Status.InodeLimit = 100_000
	})

	if err := updateQuotaMode(t, name, v1alpha1.QuotaModeEnforce); err == nil {
		t.Fatal("Account->Enforce admitted during Stamping: below-limit usage is not yet final")
	}
}

// Adopted+Account with status left completely untouched, patched to Enforce. Refused
// via RefusalUsageUnknown, asserted against the SHARED evaluator's own Message()
// rather than a hardcoded substring.
func TestTransitionIsRefusedWhenStatusIsEmpty(t *testing.T) {
	const name = "wh-transition-status-empty"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}

	err := updateQuotaMode(t, name, v1alpha1.QuotaModeEnforce)
	if err == nil {
		t.Fatal("a transition was admitted on a volume no node agent has ever reconciled -- " +
			"its zeroed usage reads as 'uses nothing', the most dangerous possible misreading")
	}
	wantMessage := enforcement.Verdict{Refusal: enforcement.RefusalUsageUnknown}.Message()
	if !strings.Contains(err.Error(), wantMessage) {
		t.Errorf("the refusal %q does not carry RefusalUsageUnknown's message %q", err, wantMessage)
	}
}

// TestTransitionIsAllowedWhenUsageFits: status Ready, project ID
// allocated, usage comfortably below both the request and the inode
// rating.
func TestTransitionIsAllowedWhenUsageFits(t *testing.T) {
	const name = "wh-transition-fits"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseReady
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 100 << 20 // well under the 1 GiB request
		v.Status.InodesUsed = 500      // well under the rating
		v.Status.InodeLimit = 100_000
	})

	if err := updateQuotaMode(t, name, v1alpha1.QuotaModeEnforce); err != nil {
		t.Fatalf("a transition was refused even though usage fits comfortably on both axes: %v", err)
	}
}

// TestTransitionIsAllowedWithForceEvenWhenOver: usage genuinely over the
// request, enforcement=Force set alongside the quotaMode patch. Force
// reopens the hole to anyone who knows the label; what closes it for data
// is the node agent's invariant, not this guard.
func TestTransitionIsAllowedWithForceEvenWhenOver(t *testing.T) {
	const name = "wh-transition-forced-over"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseReady
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 2 * gib // over the 1 GiB request
		v.Status.InodesUsed = 500
		v.Status.InodeLimit = 100_000
	})

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	latest.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	latest.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
	if err := k8sClient.Update(ctx, &latest); err != nil {
		t.Fatalf("a Forced transition was refused even though usage is over: %v", err)
	}
}

// The same fixture as the unforced Stamping row, plus the Force label, and it must
// STILL be refused.
func TestTransitionIsRefusedWithForceWhileStamping(t *testing.T) {
	const name = "wh-transition-forced-stamping"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseStamping
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 100 << 20 // 100 MiB, well under the 1 GiB request
		v.Status.InodesUsed = 500
		v.Status.InodeLimit = 100_000
	})

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	latest.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	latest.Spec.QuotaMode = v1alpha1.QuotaModeEnforce

	err := k8sClient.Update(ctx, &latest)
	if err == nil {
		t.Fatal("a FORCED transition was admitted while the walk is still Stamping. Force is " +
			"informed consent about a shortfall the operator was shown; mid-walk there is " +
			"no shortfall to show, because accounted usage reads near zero by construction")
	}
	wantMessage := enforcement.Verdict{Refusal: enforcement.RefusalUsageNotFinal}.Message()
	if !strings.Contains(err.Error(), wantMessage) {
		t.Errorf("the refusal %q does not carry RefusalUsageNotFinal's message %q", err, wantMessage)
	}
	if !strings.Contains(err.Error(), "does NOT override this") {
		t.Errorf("the refusal does not tell an operator holding a Force label why it did not "+
			"help, which is the difference between a documented scope and a silent no-op: %v", err)
	}

	// The label itself is untouched by the refusal -- there is nothing
	// to clean up and nothing to re-set. Once the walk completes, the
	// same patch succeeds on its merits or on the override, and the
	// operator does not have to notice this ever happened.
	var afterRefusal v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &afterRefusal); err != nil {
		t.Fatalf("re-fetching after the refusal: %v", err)
	}
	if afterRefusal.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Errorf("quotaMode = %q after a refused transition, want %q -- nothing was written",
			afterRefusal.Spec.QuotaMode, v1alpha1.QuotaModeAccount)
	}
}

// TestTransitionIsRefusedForAnUnrecognisedPolicyValue: enforcement label
// set to a wrong-case value, usage FITS. If the label check were deleted,
// this row would be admitted -- fitting usage is what makes the refusal
// attributable to the label check alone, not to the numbers.
func TestTransitionIsRefusedForAnUnrecognisedPolicyValue(t *testing.T) {
	const name = "wh-transition-bad-label"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	if err := k8sClient.Create(ctx, volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeAccount)); err != nil {
		t.Fatalf("creating LocalVolume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseReady
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 100 << 20
		v.Status.InodesUsed = 500
		v.Status.InodeLimit = 100_000
	})

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	const badValue = "growtoactual" // wrong case: PolicyFor is case-sensitive
	latest.Labels = map[string]string{enforcement.Label: badValue}
	latest.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
	err := k8sClient.Update(ctx, &latest)
	if err == nil {
		t.Fatalf("an update setting %s=%q was admitted -- the whole mitigation for an "+
			"untyped label is that a typo is reported loudly, not silently treated as Reject",
			enforcement.Label, badValue)
	}
	_, wantErr := enforcement.PolicyFor(map[string]string{enforcement.Label: badValue})
	if wantErr == nil || !strings.Contains(err.Error(), wantErr.Error()) {
		t.Errorf("the refusal %q does not carry PolicyFor's own message (%v), so it may not "+
			"actually name the valid values", err, wantErr)
	}
}

// Enforce -> Account is the remedy after the landmine goes off, and must be
// unconditional, regardless of usage.
func TestRelaxingEnforceToAccountIsUntouched(t *testing.T) {
	const name = "wh-relax-enforce-to-account"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	vol := volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)
	vol.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	if err := k8sClient.Create(ctx, vol); err != nil {
		t.Fatalf("creating a Force-created Adopted+Enforce volume: %v", err)
	}
	setStatus(t, name, func(v *v1alpha1.LocalVolume) {
		v.Status.Phase = v1alpha1.VolumePhaseReady
		v.Status.ProjectID = 7
		v.Status.UsedBytes = 2 * gib // still over its 1 GiB request
	})

	// Setup only: clear the Force label, unrelated to the
	// write under test below -- and load-bearing for what that write
	// actually proves, see the doc comment above.
	var afterForce v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &afterForce); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	afterForce.Labels = nil
	if err := k8sClient.Update(ctx, &afterForce); err != nil {
		t.Fatalf("clearing the Force label as test setup: %v", err)
	}

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	// Only quotaMode changes; the Force label is already gone.
	latest.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	if err := k8sClient.Update(ctx, &latest); err != nil {
		t.Fatalf("relaxing Enforce back to Account -- the remedy after the landmine goes off -- "+
			"was refused: %v", err)
	}
}

// A finalizer add and an exceeds-request label write on an already-enforcing adopted
// volume, admitted. Wedging these makes volumes undeletable.
func TestNodeAgentWritesArePassedThrough(t *testing.T) {
	const name = "wh-node-agent-writes"
	t.Cleanup(func() { cleanupVolumeAndPV(name) })

	vol := volumeAt(name, v1alpha1.ProvenanceAdopted, v1alpha1.QuotaModeEnforce)
	vol.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	if err := k8sClient.Create(ctx, vol); err != nil {
		t.Fatalf("creating a Force-created Adopted+Enforce volume: %v", err)
	}

	// Setup only: clear the Force label, unrelated to the
	// write under test below.
	var afterForce v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &afterForce); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	afterForce.Labels = nil
	if err := k8sClient.Update(ctx, &afterForce); err != nil {
		t.Fatalf("clearing the Force label as test setup: %v", err)
	}

	var latest v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &latest); err != nil {
		t.Fatalf("re-fetching: %v", err)
	}
	latest.Finalizers = []string{"localvolume.k8s.maxf.dev/test-finalizer"}
	latest.Labels = map[string]string{agent.LabelExceedsRequest: "true"}
	if err := k8sClient.Update(ctx, &latest); err != nil {
		t.Fatalf("a finalizer add and an exceeds-request label write on an already-enforcing "+
			"adopted volume was refused: %v -- this would make the volume undeletable", err)
	}
}
