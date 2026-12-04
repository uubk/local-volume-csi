// SPDX-License-Identifier: Apache-2.0

package retained

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/retained/retainedtest"
)

// withClaim returns a copy of lv with spec.claim set to the given
// namespace, name and uid.
func withClaim(lv *v1alpha1.LocalVolume, ns, name, uid string) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Claim = &v1alpha1.ClaimRef{Namespace: ns, Name: name, UID: uid}
	return lv
}

// withoutClaim is the shape internal/controller/adoption leaves when the source
// PV's claimRef was absent or partial (claimFrom returns nil).
func withoutClaim(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Claim = nil
	return lv
}

// withSwapCompleted is retainedtest.WithSwapInFlight with completedAt
// stamped and the claim snapshot cleared.
func withSwapCompleted(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = retainedtest.WithSwapInFlight(lv)
	done := metav1.Now()
	lv.Spec.Swap.CompletedAt = &done
	lv.Spec.Swap.Claim = nil
	return lv
}

// cleanupRecord is the shape internal/controller/legacygc/reconciler.go creates:
// legacyCleanup true, Provenance Native, no claim.
func cleanupRecord(name string) *v1alpha1.LocalVolume {
	lv := withoutClaim(retainedtest.ReadyVolume(name))
	lv.Spec.LegacyCleanup = true
	lv.Status = v1alpha1.LocalVolumeStatus{}
	return lv
}

// otherDriverPV is retainedtest.PVIn's shape but naming a CSI driver
// that is neither this one nor upstream's local-path-provisioner: a PV
// Foreign's second branch (pv.Spec.CSI.Driver != csi.DriverName) exists
// to catch, as opposed to retainedtest.LegacyPV's no-CSI-source shape,
// which its first branch catches.
func otherDriverPV(name string, phase corev1.PersistentVolumePhase, policy corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolume {
	pv := retainedtest.PVIn(name, phase, policy)
	pv.Spec.CSI.Driver = "other.example.com"
	return pv
}

func TestEvaluate(t *testing.T) {
	released := func(name string) *corev1.PersistentVolume {
		return retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
			retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID)
	}
	former := func(name string) *v1alpha1.ClaimRef {
		return &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-" + name, UID: retainedtest.OriginalUID}
	}

	for _, tc := range []struct {
		name       string
		volume     *v1alpha1.LocalVolume
		pv         *corev1.PersistentVolume
		want       Action
		wantClaim  *v1alpha1.ClaimRef
		wantFormer *v1alpha1.ClaimRef
		catches    string
	}{
		{
			name:   "cleanup record with a Released/Retain PV: StandDown",
			volume: cleanupRecord("gc"),
			pv:     released("gc"),
			want:   ActionStandDown,
			catches: "an implementation that marks a legacy-GC cleanup record, which describes " +
				"a directory being erased and never a volume with a claim to lose",
		},
		{
			name:   "in-flight swap with a Released/Retain PV: StandDown",
			volume: retainedtest.WithSwapInFlight(retainedtest.ReadyVolume("swap")),
			pv:     released("swap"),
			want:   ActionStandDown,
			catches: "the deadlock: between swap steps 3a and 3b the legacy PV is Released " +
				"under the Retain step 1 patched, a mark flips the phase to Retained, and " +
				"internal/policy/swap's PreconditionFailure then returns StepWait forever",
		},
		{
			name:       "COMPLETED swap with a Released/Retain PV: Mark",
			volume:     withSwapCompleted(retainedtest.ReadyVolume("done")),
			pv:         released("done"),
			want:       ActionMark,
			wantFormer: former("done"),
			catches: "a stand-down keyed on spec.swap being present rather than on " +
				"completedAt being unset -- every swapped volume would be unretainable forever",
		},
		{
			name:   "PV absent, marked: Hold",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("gone"), former("gone")),
			pv:     nil,
			want:   ActionHold,
			catches: "clearing on an absent PV, which erases the only record of ownership at " +
				"the moment it becomes most valuable",
		},
		{
			name:   "PV absent, unmarked: Hold",
			volume: retainedtest.ReadyVolume("never"),
			pv:     nil,
			want:   ActionHold,
			catches: "marking on an absent PV -- a Ready volume mid-DeleteVolume, or a hand-made " +
				"one, would read Retained",
		},
		{
			name:       "Released/Retain, unmarked: Mark, formerClaim from the PV's claimRef",
			volume:     withClaim(retainedtest.ReadyVolume("m"), retainedtest.ClaimNS, "stale-name", "uid-stale"),
			pv:         released("m"),
			want:       ActionMark,
			wantFormer: former("m"),
			catches: "a snapshot taken from spec.claim instead of PV.spec.claimRef -- the " +
				"fixture makes the two disagree so only the PV's value passes",
		},
		{
			name:   "Released/Retain, already marked: Hold",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("idem"), former("idem")),
			pv:     released("idem"),
			want:   ActionHold,
			catches: "re-marking on every pass, which would move retainedAt with every " +
				"controller restart; retainedAt is written once only",
		},
		{
			name:   "Released/DELETE, marked: Clear",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("flip"), former("flip")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("flip", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-flip", retainedtest.OriginalUID),
			want: ActionClear,
			catches: "a predicate on phase alone; an operator flipping Retain to Delete chose " +
				"the provisioner's reclaim route and the mark must not outlive that choice",
		},
		{
			name:   "Bound to the SAME claim, marked: Clear, no refresh",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("same"), former("same")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("same", corev1.VolumeBound, corev1.PersistentVolumeReclaimRetain),
				retainedtest.ClaimNS, "data-same", retainedtest.OriginalUID),
			want:      ActionClear,
			wantClaim: nil,
			catches: "a refresh that rewrites spec.claim on every Bound observation even when " +
				"nothing changed -- one spec patch per resync per volume in the cluster",
		},
		{
			name:   "Bound to a NEW claim, marked: Clear AND refresh",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("rebind"), former("rebind")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("rebind", corev1.VolumeBound, corev1.PersistentVolumeReclaimRetain),
				retainedtest.ClaimNS, "data-rebind", "uid-new"),
			want:      ActionClear,
			wantClaim: &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-rebind", UID: "uid-new"},
			catches: "a rebind that clears the mark but leaves spec.claim naming the deleted " +
				"claim: the burn-down labels and the descriptor would name the " +
				"wrong owner",
		},
		{
			name:   "Bound to a new claim, UNmarked: Hold with refresh",
			volume: retainedtest.ReadyVolume("handover"),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("handover", corev1.VolumeBound, corev1.PersistentVolumeReclaimDelete),
				"team-b", "moved", "uid-b"),
			want:      ActionHold,
			wantClaim: &v1alpha1.ClaimRef{Namespace: "team-b", Name: "moved", UID: "uid-b"},
			catches: "a refresh keyed on the retention transition rather than on the general " +
				"rule that spec.claim mirrors the PV's bound claim",
		},
		{
			name:   "Bound, spec.claim nil (adoption's partial claimRef): Hold with refresh",
			volume: withoutClaim(retainedtest.ReadyVolume("adopted")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("adopted", corev1.VolumeBound, corev1.PersistentVolumeReclaimRetain),
				retainedtest.ClaimNS, "data-adopted", retainedtest.OriginalUID),
			want:      ActionHold,
			wantClaim: &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-adopted", UID: retainedtest.OriginalUID},
			catches: "a nil dereference of spec.claim, or a refresh that only fires when a " +
				"previous claim existed to differ from",
		},
		{
			name:   "Available (claimRef cleared), marked: Clear, no refresh",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("avail"), former("avail")),
			pv:     retainedtest.PVIn("avail", corev1.VolumeAvailable, corev1.PersistentVolumeReclaimRetain),
			want:   ActionClear,
			catches: "a clear keyed on Bound only -- the volume would read Retained for the " +
				"whole window between the admin clearing claimRef and a new claim binding, " +
				"which is exactly when the delete guard refuses deletion as 'prepared for " +
				"re-binding'",
		},
		{
			name:   "Available PRE-BOUND (claimRef without UID), marked: Clear, no refresh",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("prebound"), former("prebound")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("prebound", corev1.VolumeAvailable, corev1.PersistentVolumeReclaimRetain),
				retainedtest.ClaimNS, "data-prebound", ""),
			want:      ActionClear,
			wantClaim: nil,
			catches: "boundClaimOf's phase gate: an Available PV, pre-bound or not, never drives " +
				"a refresh -- that gate is reached and returns before any UID check, so this row " +
				"alone does not pin the UID-emptiness guard (see the Bound-with-empty-UID row for " +
				"that)",
		},
		{
			name:   "Bound with an EMPTY-UID claimRef (hand-edited PV), unmarked: Hold, no refresh",
			volume: retainedtest.ReadyVolume("boundnouid"),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("boundnouid", corev1.VolumeBound, corev1.PersistentVolumeReclaimRetain),
				retainedtest.ClaimNS, "data-boundnouid", ""),
			want:      ActionHold,
			wantClaim: nil,
			catches: "a refresh from a Bound PV whose claimRef carries no UID -- unreachable " +
				"through kube-controller-manager's own binding, which writes the UID and the " +
				"phase together, but reachable by a hand-edited PV, and a refresh there would " +
				"name a claim that was never bound",
		},
		{
			name:       "Released/Retain with NIL claimRef: Mark, formerClaim from spec.claim",
			volume:     retainedtest.ReadyVolume("noref"),
			pv:         retainedtest.PVIn("noref", corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
			want:       ActionMark,
			wantFormer: former("noref"),
			catches: "a mark that dereferences a nil claimRef, or one that writes no " +
				"formerClaim when spec.claim could have supplied it",
		},
		{
			name:       "Released/Retain, nil claimRef AND nil spec.claim: Mark with no formerClaim",
			volume:     withoutClaim(retainedtest.ReadyVolume("nothing")),
			pv:         retainedtest.PVIn("nothing", corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
			want:       ActionMark,
			wantFormer: nil,
			catches: "a mark that writes a ClaimRef with empty namespace and name, which the " +
				"apiserver rejects (MinLength=1) so the mark would fail forever",
		},
		{
			name:   "Released/Retain, claimRef with EMPTY namespace: fallback to spec.claim",
			volume: retainedtest.ReadyVolume("partial"),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("partial", corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
				"", "data-partial", retainedtest.OriginalUID),
			want:       ActionMark,
			wantFormer: former("partial"),
			catches: "a fallback that only checks claimRef == nil and not its two required " +
				"fields",
		},
		{
			name:   "Pending (fresh PV, external-provisioner's claimRef without UID), unmarked: Hold",
			volume: retainedtest.ReadyVolume("fresh"),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("fresh", corev1.VolumePending, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-fresh", ""),
			want:      ActionHold,
			wantClaim: nil,
			catches:   "marking or refreshing on a PV that has not been bound yet",
		},
		{
			name:   "Failed/Delete, marked: Clear",
			volume: retainedtest.WithMark(retainedtest.ReadyVolume("failed"), former("failed")),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("failed", corev1.VolumeFailed, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-failed", retainedtest.OriginalUID),
			want: ActionClear,
			catches: "a special case for Failed; under Retain it is unreachable and under " +
				"Delete the operator asked for deletion",
		},
		{
			name:   "a FOREIGN PV Released under Delete with an adopted record: Mark",
			volume: retainedtest.AdoptedVolume("legacy"),
			pv: retainedtest.WithClaimRef(retainedtest.LegacyPV("legacy", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-legacy", retainedtest.OriginalUID),
			want:       ActionMark,
			wantFormer: former("legacy"),
			catches: "treating every Released/Delete PV as an in-flight DeleteVolume: only the " +
				"original provisioner handles this PV, and legacy GC skips adopted records",
		},
		{
			name:   "a PV belonging to ANOTHER driver, Released under Delete, unmarked: Mark",
			volume: retainedtest.AdoptedVolume("otherdriver"),
			pv: retainedtest.WithClaimRef(otherDriverPV("otherdriver", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-otherdriver", retainedtest.OriginalUID),
			want:       ActionMark,
			wantFormer: former("otherdriver"),
			catches: "treating another CSI driver's PV as our in-flight deletion; " +
				"its provisioner may still delete it",
		},
		{
			name:   "this driver's OWN PV Released under Delete: Hold (the in-flight DeleteVolume path)",
			volume: retainedtest.ReadyVolume("ours"),
			pv: retainedtest.WithClaimRef(retainedtest.PVIn("ours", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-ours", retainedtest.OriginalUID),
			want: ActionHold,
			catches: "a widening that drops the Foreign test and marks every Released/Delete PV, " +
				"including one external-provisioner is about to DeleteVolume",
		},
		{
			name:   "a foreign PV Released under Delete, ALREADY marked: Hold",
			volume: retainedtest.WithMark(retainedtest.AdoptedVolume("legacy2"), former("legacy2")),
			pv: retainedtest.WithClaimRef(retainedtest.LegacyPV("legacy2", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete),
				retainedtest.ClaimNS, "data-legacy2", retainedtest.OriginalUID),
			want:    ActionHold,
			catches: "re-marking every pass",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.volume, tc.pv)
			if got.Action != tc.want {
				t.Fatalf("Action = %q, want %q (catches: %s)\nmessage: %s", got.Action, tc.want, tc.catches, got.Message)
			}
			if !reflect.DeepEqual(got.Claim, tc.wantClaim) {
				t.Fatalf("Claim = %+v, want %+v (catches: %s)", got.Claim, tc.wantClaim, tc.catches)
			}
			if tc.want == ActionMark && !reflect.DeepEqual(got.FormerClaim, tc.wantFormer) {
				t.Fatalf("FormerClaim = %+v, want %+v (catches: %s)", got.FormerClaim, tc.wantFormer, tc.catches)
			}
			if got.Message == "" {
				t.Fatalf("Message is empty; every verdict names its reason for the event and the log")
			}
		})
	}
}

// TestEvaluateNeverMutatesItsInputs pins that Evaluate is pure: the
// reconciler DeepCopies before patching and relies on the original being
// untouched to compute the merge patch.
func TestEvaluateNeverMutatesItsInputs(t *testing.T) {
	volume := retainedtest.WithMark(retainedtest.ReadyVolume("pure"), &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-pure", UID: retainedtest.OriginalUID})
	pv := retainedtest.WithClaimRef(retainedtest.PVIn("pure", corev1.VolumeBound, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-pure", "uid-new")
	volumeBefore, pvBefore := volume.DeepCopy(), pv.DeepCopy()

	_ = Evaluate(volume, pv)

	if !reflect.DeepEqual(volume, volumeBefore) {
		t.Fatalf("Evaluate mutated the LocalVolume")
	}
	if !reflect.DeepEqual(pv, pvBefore) {
		t.Fatalf("Evaluate mutated the PersistentVolume")
	}
}
