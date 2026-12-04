// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/swap/swaptest"
)

// TestEvaluate is the six-row design-spec table plus its refusals, one
// row per Step and one per Refusal. Every row
// names, in catches, the wrong implementation it discriminates against;
// a row that could not name one would be decorative and does not appear
// here.
func TestEvaluate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		volume   *v1alpha1.LocalVolume
		pv       *corev1.PersistentVolume
		claim    *corev1.PersistentVolumeClaim
		pods     []corev1.Pod
		want     Step
		refusal  Refusal
		wantPods []string
		catches  string
	}{
		{
			name:   "no spec.swap, PV carries no trigger: Ignore",
			volume: swaptest.AdoptedVolume("vol-a"),
			pv:     swaptest.WithoutTrigger(swaptest.LegacyPV("vol-a", swaptest.TestPoolPath+"/vol-a")),
			want:   StepIgnore,
			catches: "an implementation that treats the mere existence of an adoptable " +
				"legacy PV as a request, which would try to swap every legacy volume in the " +
				"cluster without an operator request",
		},
		{
			name:   "no spec.swap, PV carries the trigger: Capture",
			volume: swaptest.AdoptedVolume("vol-b"),
			pv:     swaptest.LegacyPV("vol-b", swaptest.TestPoolPath+"/vol-b"),
			want:   StepCapture,
			catches: "an implementation that requires spec.swap to already be set before " +
				"doing anything, which would never start a swap for any volume",
		},
		{
			name:    "no spec.swap, trigger copied onto an already-CSI PV: Refuse/NotLegacy",
			volume:  swaptest.AdoptedVolume("vol-nl"),
			pv:      withSwapAnnotation(swaptest.CsiPV("vol-nl")),
			want:    StepRefuse,
			refusal: RefusalNotLegacy,
			catches: "an implementation that decides legacy-vs-replacement from the " +
				"annotation instead of pv.Spec.CSI (Ambiguity 2), which would re-capture an " +
				"already-migrated volume the instant its trigger annotation is copied " +
				"forward -- exactly the failure the metadata allowlist exists to " +
				"prevent from happening on the OTHER side of the swap",
		},
		{
			name:   "spec.swap set, PVC bound to legacy PV, no pods: DeleteClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-c")),
			pv:     swaptest.LegacyPV("vol-c", swaptest.TestPoolPath+"/vol-c"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-c"), "vol-c"),
			want:   StepDeleteClaim,
			catches: "an implementation that never advances past capture -- e.g. treating " +
				"a bound claim under a legacy PV as StepWait -- which would strand every " +
				"swap at row 1 forever",
		},
		{
			name:   "spec.swap set, PVC bound, one pod using it: Refuse/ClaimInUse, pod named",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-d")),
			pv:     swaptest.LegacyPV("vol-d", swaptest.TestPoolPath+"/vol-d"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-d"), "vol-d"),
			pods: []corev1.Pod{
				*swaptest.PodUsing(swaptest.ClaimNamespace, "app-0", swaptest.TenantClaimName("vol-d")),
			},
			want:     StepRefuse,
			refusal:  RefusalClaimInUse,
			wantPods: []string{"app-0"},
			catches: "an implementation that issues the PVC delete regardless of pod " +
				"references -- exactly the Evicted-pods trap, a PVC wedged in " +
				"Terminating because nothing checked for a workload the operator never " +
				"scaled down",
		},
		{
			name:   "trigger set, the claim of that name is bound to ANOTHER volume: Refuse/ForeignClaim",
			volume: swaptest.AdoptedVolume("vol-ca"),
			pv:     swaptest.LegacyPV("vol-ca", swaptest.TestPoolPath+"/vol-ca"),
			claim: swaptest.RecreatedClaim(swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-ca"), "pvc-native")),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a capture that trusts spec.claim's namespace and name, snapshotting a claim " +
				"that belongs to another volume and giving the delete step its UID",
		},
		{
			name:   "spec.swap set, the claim was recreated and bound to ANOTHER volume: Refuse/ForeignClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-ra")),
			pv:     swaptest.LegacyPV("vol-ra", swaptest.TestPoolPath+"/vol-ra"),
			claim: swaptest.RecreatedClaim(swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-ra"), "pvc-native")),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a row 1 that matches the claim by name: it deletes a claim bound to an " +
				"unrelated volume, whose data goes with it under reclaimPolicy Delete",
		},
		{
			name:   "the same with the legacy PV already gone: Refuse/ForeignClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-rb")),
			claim: swaptest.RecreatedClaim(swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-rb"), "pvc-native")),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a check that reads the volume name off the legacy PV, which does not exist " +
				"between StepDeleteVolume and StepCreateReplacement",
		},
		{
			name:   "a foreign claim that a pod is using: Refuse/ForeignClaim, not ClaimInUse",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-rc")),
			pv:     swaptest.LegacyPV("vol-rc", swaptest.TestPoolPath+"/vol-rc"),
			claim: swaptest.RecreatedClaim(swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-rc"), "pvc-native")),
			pods: []corev1.Pod{
				*swaptest.PodUsing(swaptest.ClaimNamespace, "app-0", swaptest.TenantClaimName("vol-rc")),
			},
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a check placed after the pod gate, which tells the operator to scale down a " +
				"workload whose claim the swap must not touch at all",
		},
		{
			name:   "the CAPTURED claim, unbound at capture, has since bound to another volume: Refuse/ForeignClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-rd")),
			pv:     swaptest.LegacyPV("vol-rd", swaptest.TestPoolPath+"/vol-rd"),
			claim: swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-rd"), "pvc-native"),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a check on the claim's UID alone: an unbound claim keeps its UID while the " +
				"binder gives it a volume with data in it",
		},
		{
			name:   "spec.swap set, the claim was recreated and is still UNBOUND: Refuse/ForeignClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-re")),
			pv:     swaptest.LegacyPV("vol-re", swaptest.TestPoolPath+"/vol-re"),
			claim: swaptest.RecreatedClaim(swaptest.PendingClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-re"))),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "a check on spec.volumeName alone, which sends an uncaptured claim on to the " +
				"delete step -- where the UID precondition rejects it on every pass, an error loop " +
				"with no event -- and a StepWait, which reads as progress on the gauge",
		},
		{
			name:   "spec.swap set, the claim was recreated naming the legacy PV: Refuse/ForeignClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-rf")),
			pv:     swaptest.LegacyPV("vol-rf", swaptest.TestPoolPath+"/vol-rf"),
			claim: swaptest.RecreatedClaim(swaptest.BoundClaim(
				swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-rf"), "vol-rf")),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "treating any claim on the right volume as the captured one: it would be " +
				"deleted and replaced by a snapshot of a different object",
		},
		{
			name:   "spec.swap set, the CAPTURED claim is still unbound: DeleteClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-rg")),
			pv:     swaptest.LegacyPV("vol-rg", swaptest.TestPoolPath+"/vol-rg"),
			claim:  swaptest.PendingClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-rg")),
			want:   StepDeleteClaim,
			catches: "a check that requires spec.volumeName to equal this volume's name, refusing " +
				"a claim the swap itself captured while it named no volume",
		},
		{
			name:   "spec.swap set, PVC terminating: Wait",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-e")),
			pv:     swaptest.LegacyPV("vol-e", swaptest.TestPoolPath+"/vol-e"),
			claim:  swaptest.TerminatingClaim(swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-e"), "vol-e")),
			want:   StepWait,
			catches: "an implementation that reads a terminating claim with no pod " +
				"references as 'gone' rather than 'on its way out' (Ambiguity 1), " +
				"proceeding straight to StepDeleteVolume and deleting the PV out from under " +
				"a PVC that has not finished releasing",
		},
		{
			name:   "spec.swap set, no PVC, legacy PV present: DeleteVolume",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-f")),
			pv:     swaptest.LegacyPV("vol-f", swaptest.TestPoolPath+"/vol-f"),
			want:   StepDeleteVolume,
			catches: "an implementation that requires a claim to be present before " +
				"considering the PV at all, which would strand a volume between steps 3a " +
				"and 3b forever",
		},
		{
			name:   "spec.swap set, no PVC, no PV: CreateReplacement",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-g")),
			want:   StepCreateReplacement,
			catches: "an implementation that treats a nil PV as an error, or as StepWait, " +
				"instead of the deliberate mid-sequence gap step 3b leaves -- which would " +
				"strand every swap between steps 3b and 4 with nothing able to move it " +
				"forward",
		},
		{
			name:   "spec.swap set, CSI PV present, no PVC: RecreateClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-h")),
			pv:     swaptest.CsiPV("vol-h"),
			want:   StepRecreateClaim,
			catches: "an implementation that cannot distinguish the replacement PV from " +
				"the legacy one (Ambiguity 2) and re-issues StepDeleteVolume against the " +
				"object it just created",
		},
		{
			name:   "spec.swap set, CSI PV present, PVC bound to it: Complete",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-i")),
			pv:     swaptest.CsiPV("vol-i"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-i"), "vol-i"),
			want:   StepComplete,
			catches: "an implementation that never recognizes completion once the claim " +
				"rebinds to the replacement, leaving spec.swap in flight forever and the " +
				"volume permanently un-swapped-looking to any consumer of spec.swap",
		},
		{
			name:   "spec.swap.completedAt set: Ignore",
			volume: withSwapCompleted(swaptest.AdoptedVolume("vol-j")),
			pv:     swaptest.CsiPV("vol-j"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-j"), "vol-j"),
			want:   StepIgnore,
			catches: "an implementation that keeps reprocessing a completed swap forever, " +
				"e.g. one that checks spec.swap != nil without also checking CompletedAt",
		},
		{
			name:    "spec.legacyCleanup true: Refuse/CleanupRecord",
			volume:  cleanupRecord("vol-k"),
			pv:      swaptest.LegacyPV("vol-k", swaptest.TestPoolPath+"/vol-k"),
			want:    StepRefuse,
			refusal: RefusalCleanupRecord,
			catches: "an implementation that checks Provenance before LegacyCleanup, which " +
				"would misreport this refusal as NotAdopted -- every real cleanup record IS " +
				"Provenance Native (internal/controller/legacygc/reconciler.go) -- handing the " +
				"operator the wrong reason on the event",
		},
		{
			name:    "provenance Native: Refuse/NotAdopted",
			volume:  nativeVolume("vol-l"),
			pv:      swaptest.LegacyPV("vol-l", swaptest.TestPoolPath+"/vol-l"),
			want:    StepRefuse,
			refusal: RefusalNotAdopted,
			catches: "an implementation that checks only LegacyCleanup and lets any " +
				"non-adopted volume through to StepCapture, e.g. a natively-provisioned " +
				"volume whose PV was somehow annotated with the swap trigger",
		},
		{
			name:    "Ready check: phase Stamping, stampCompletedAt nil: Refuse/NotReady",
			volume:  stampingVolume("vol-m"),
			pv:      swaptest.LegacyPV("vol-m", swaptest.TestPoolPath+"/vol-m"),
			want:    StepRefuse,
			refusal: RefusalNotReady,
			catches: "an implementation that checks StampCompletedAt before Phase, or omits " +
				"the Phase check entirely -- either would misreport a volume still mid-walk " +
				"as merely StampIncomplete, and would let a non-Ready volume in a DIFFERENT " +
				"phase (Failed, Releasing, Orphaned) with a stale stampCompletedAt from a " +
				"PRIOR walk straight through to StepCapture",
		},
		{
			name:   "CSI PV present, claim exists but VolumeName was never set: Wait",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-p")),
			pv:     swaptest.CsiPV("vol-p"),
			claim:  swaptest.PendingClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-p")),
			want:   StepWait,
			catches: "an implementation that treats any non-terminating claim as bound once " +
				"the replacement PV exists: it would stamp " +
				"swapped-at and clear the snapshot for a claim that was never " +
				"even directed at this PV -- e.g. one an operator or a StatefulSet's " +
				"volumeClaimTemplates recreated independently at the same name (see " +
				"swaptest.PendingClaim's doc; StepRecreateClaim itself always writes VolumeName at " +
				"create time, so this is NOT its own aftermath) -- and if binding then fails, " +
				"the volume is marked swapped with a permanently Pending PVC and no record " +
				"left to rebuild it",
		},
		{
			name:   "CSI PV present, claim bound to a DIFFERENT PV: Wait",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-q")),
			pv:     swaptest.CsiPV("vol-q"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-q"), "some-other-pv"),
			want:   StepWait,
			catches: "an implementation that checks claim.Status.Phase == Bound without " +
				"also checking claim.Spec.VolumeName == pv.Name, which would accept a claim " +
				"bound to an unrelated PV (a name collision at the tenant's chosen claim " +
				"name) as evidence THIS swap completed",
		},
		// Foreign-claim rows: the state between the two rows above -- a claim bound to
		// OUR PV that we did not create -- which neither of them reaches.
		{
			name:    "CSI PV present, a FOREIGN claim bound to OUR PV: Refuse/ForeignClaim",
			volume:  swaptest.WithSwap(swaptest.AdoptedVolume("vol-fc")),
			pv:      swaptest.CsiPV("vol-fc"),
			claim:   foreignBoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-fc"), "vol-fc"),
			want:    StepRefuse,
			refusal: RefusalForeignClaim,
			catches: "silent metadata loss: a StatefulSet rebuilding its volumeClaimTemplates PVC between " +
				"steps 4 and 5 means recreateClaim NEVER RUNS (Evaluate returns StepWait " +
				"while that claim's VolumeName is empty), the binder then binds it to our " +
				"UID-less claimRef and writes VolumeName itself, both StepComplete " +
				"conjuncts pass, and complete() nils spec.swap.Claim -- so the tenant's " +
				"captured labels and annotations are gone permanently while the swap " +
				"reports success and the gauge reads InFlight throughout",
		},
		{
			name:   "CSI PV present, OUR recreated claim carrying bind-completed: still Complete",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-fd")),
			pv:     swaptest.CsiPV("vol-fd"),
			claim:  ourRecreatedBoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-fd"), "vol-fd"),
			want:   StepComplete,
			catches: "a ForeignClaim guard keyed on the WRONG binder annotation, or on " +
				"'carries any binder annotation at all'. bindClaimToVolume adds " +
				"pv.kubernetes.io/bind-completed to EVERY claim it binds, ours included, " +
				"outside the shouldBind branch -- only bound-by-controller sits inside it. " +
				"A guard reading bind-completed would refuse every successful swap, and the " +
				"vol-i Complete row above cannot catch that: its claim carries no " +
				"annotations at all",
		},
		{
			name:   "CSI PV present, claim's VolumeName written but Phase not yet Bound: Wait",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-qb")),
			pv:     swaptest.CsiPV("vol-qb"),
			claim:  swaptest.BoundClaimNotYetBound(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-qb"), "vol-qb"),
			want:   StepWait,
			catches: "an implementation that checks claim.Spec.VolumeName == pv.Name " +
				"without also checking Status.Phase == Bound, which would accept the state " +
				"StepRecreateClaim itself leaves behind (VolumeName written at create " +
				"time -- with Phase still Pending until the " +
				"binder's SEPARATE status write) as evidence binding finished; unlike " +
				"swaptest.PendingClaim (empty VolumeName, already caught by the VolumeName " +
				"conjunct alone), only this shape exercises Phase",
		},
		{
			name: "spec.swap in flight, volume drifted out of Ready (legacy PV and " +
				"claim already gone): Wait, not Refuse",
			volume: func() *v1alpha1.LocalVolume {
				lv := swaptest.WithSwap(swaptest.AdoptedVolume("vol-r"))
				lv.Status.Phase = v1alpha1.VolumePhaseFailed
				return lv
			}(),
			want: StepWait,
			catches: "an implementation that keeps returning StepRefuse for a mid-flight " +
				"precondition drift: Verdict carries no requeue signal, so a mid-flight " +
				"StepRefuse cannot be told apart from row 0's stop-and-event refusal, and " +
				"could strand a volume already past StepDeleteVolume -- legacy PV and claim " +
				"both already gone, exactly the window StepCreateReplacement's own doc names " +
				"-- with nothing left watching it",
		},
		{
			name:   "spec.swap set, PVC bound, a same-named claim used in ANOTHER namespace: DeleteClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-s")),
			pv:     swaptest.LegacyPV("vol-s", swaptest.TestPoolPath+"/vol-s"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-s"), "vol-s"),
			pods: []corev1.Pod{
				*swaptest.PodUsing("other-ns", "stranger", swaptest.TenantClaimName("vol-s")),
			},
			want: StepDeleteClaim,
			catches: "an implementation that matches pods by claim NAME alone, ignoring " +
				"namespace, which would refuse a swap over a same-named PVC in a completely " +
				"different namespace -- a false ClaimInUse the operator can never resolve, " +
				"since there is nothing in the claim's own namespace to scale down",
		},
		{
			// Matching a pod on namespace alone, ignoring
			// claim name, would refuse this row -- a pod that shares the
			// claim's namespace but mounts a DIFFERENT claim -- which
			// makes the gate "is the namespace busy" rather than "is
			// THIS claim busy", and would block every migration sharing
			// a namespace with any other workload.
			name:   "spec.swap set, PVC bound, a pod in the SAME namespace mounting a DIFFERENT claim: DeleteClaim",
			volume: swaptest.WithSwap(swaptest.AdoptedVolume("vol-t")),
			pv:     swaptest.LegacyPV("vol-t", swaptest.TestPoolPath+"/vol-t"),
			claim:  swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName("vol-t"), "vol-t"),
			pods: []corev1.Pod{
				*swaptest.PodUsing(swaptest.ClaimNamespace, "neighbor-0", "some-other-tenant-claim"),
			},
			want: StepDeleteClaim,
			catches: "an implementation that matches pods by namespace alone, ignoring claim " +
				"name, which would refuse a swap whenever ANY pod happens to share the " +
				"claim's namespace -- a false ClaimInUse the operator can never resolve, " +
				"since the pod named in the event does not even reference this claim",
		},
		{
			name:    "Ready but stampCompletedAt nil: Refuse/StampIncomplete",
			volume:  withoutStampCompleted(swaptest.AdoptedVolume("vol-n")),
			pv:      swaptest.LegacyPV("vol-n", swaptest.TestPoolPath+"/vol-n"),
			want:    StepRefuse,
			refusal: RefusalStampIncomplete,
			catches: "an implementation that reads Phase Ready alone as sufficient, which " +
				"would swap an upgraded volume lacking a completed stamp " +
				"before establishing usage numbers CSI can trust",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.volume, tc.pv, tc.claim, tc.pods)
			if got.Step != tc.want {
				t.Errorf("Step = %v, want %v (verdict: %+v)", got.Step, tc.want, got)
			}
			if got.Refusal != tc.refusal {
				t.Errorf("Refusal = %v, want %v (verdict: %+v)", got.Refusal, tc.refusal, got)
			}
			if !reflect.DeepEqual(got.Pods, tc.wantPods) {
				t.Errorf("Pods = %v, want %v", got.Pods, tc.wantPods)
			}
			if tc.want == StepRefuse && got.Message == "" {
				t.Errorf("a Refuse verdict must carry an operator-facing Message")
			}
		})
	}
}

// The captured snapshot takes precedence over spec.claim.
func TestClaimName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		volume   *v1alpha1.LocalVolume
		wantNS   string
		wantName string
		wantOK   bool
		catches  string
	}{
		{
			name:     "before capture: spec.claim is the source",
			volume:   swaptest.AdoptedVolume("vol-x"),
			wantNS:   swaptest.ClaimNamespace,
			wantName: swaptest.TenantClaimName("vol-x"),
			wantOK:   true,
			catches: "an implementation that only ever reads spec.swap.claim, which would " +
				"return not-ok for every volume that has not been captured yet -- StepCapture " +
				"itself needs to resolve the pre-capture claim to build the snapshot",
		},
		{
			name:     "mid-swap: the captured snapshot wins over stale spec.claim",
			volume:   swaptest.WithSwap(swaptest.AdoptedVolume("vol-y")),
			wantNS:   swaptest.ClaimNamespace,
			wantName: swaptest.TenantClaimName("vol-y"),
			wantOK:   true,
			catches: "an implementation that prefers spec.claim, which is refreshed only " +
				"at StepComplete and so names a stale generation of the claim for the " +
				"whole middle of the sequence",
		},
		{
			name:   "neither set: not ok",
			volume: nativeVolume("vol-z"),
			wantOK: false,
			catches: "an implementation that returns a zero-value namespace/name pair as " +
				"if it were meaningful instead of reporting not-ok, which a caller could " +
				"mistake for 'the empty namespace, the empty name' and Get() with a " +
				"NotFound that looks like the claim's own absence rather than the volume " +
				"never having named one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns, name, ok := ClaimName(tc.volume)
			if ok != tc.wantOK || ns != tc.wantNS || name != tc.wantName {
				t.Errorf("ClaimName() = (%q, %q, %v), want (%q, %q, %v)",
					ns, name, ok, tc.wantNS, tc.wantName, tc.wantOK)
			}
		})
	}
}

// TestRefusalVocabularyIsFullyEnumerated guards AllRefusals' own doc
// promise: that a Refusal constant added to the block above without a
// matching entry in AllRefusals fails a test rather than silently
// under-counting in every consumer that ranges over the slice --
// internal/controller/swap's Collector among them. This is the hand-list-plus-test
// is allowed in place of deriving AllRefusals
// without any list at all: Go constants carry no runtime enumeration, so
// this test parses evaluate.go's own source with go/parser (source-text
// introspection, not the reflect package) and counts the Refusal-typed
// identifiers declared in its const block directly, rather than trusting
// a second hand-maintained list here that could drift from AllRefusals
// exactly as RefusalSwapNoClaim's bare-string-literal predecessor drifted
// from the vocabulary it belonged in.
func TestRefusalVocabularyIsFullyEnumerated(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "evaluate.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing evaluate.go: %v", err)
	}

	declared := 0
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "Refusal" {
				continue
			}
			declared += len(vs.Names)
		}
	}

	if declared != len(AllRefusals) {
		t.Fatalf("evaluate.go declares %d Refusal constants but AllRefusals lists %d",
			declared, len(AllRefusals))
	}
}

// TestClaimClassNameMatchesUpstream: the class a claim
// names is resolved the way kube-controller-manager and upstream
// local-path-provisioner resolve it -- the deprecated
// volume.beta.kubernetes.io/storage-class annotation FIRST, then
// spec.storageClassName. An old cluster's claims carry only the
// annotation, and the DefaultStorageClass admission plugin does not
// populate the field when only the annotation is present.
func TestClaimClassNameMatchesUpstream(t *testing.T) {
	field := "from-field"
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.PersistentVolumeClaim)
		want   string
	}{
		{"neither", func(*corev1.PersistentVolumeClaim) {}, ""},
		{"field only", func(c *corev1.PersistentVolumeClaim) { c.Spec.StorageClassName = &field }, "from-field"},
		{"annotation only", func(c *corev1.PersistentVolumeClaim) {
			c.Annotations = map[string]string{"volume.beta.kubernetes.io/storage-class": "from-annotation"}
		}, "from-annotation"},
		{"both: the annotation wins, as upstream", func(c *corev1.PersistentVolumeClaim) {
			c.Spec.StorageClassName = &field
			c.Annotations = map[string]string{"volume.beta.kubernetes.io/storage-class": "from-annotation"}
		}, "from-annotation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := swaptest.PendingClaim(swaptest.ClaimNamespace, "c")
			tc.mutate(claim)
			if got := ClaimClassName(claim); got != tc.want {
				t.Fatalf("ClaimClassName = %q, want %q", got, tc.want)
			}
		})
	}
}

// withoutStampCompleted models an upgraded Adopted volume already Ready but
// lacking a completion timestamp.
func withoutStampCompleted(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Status.StampCompletedAt = nil
	return lv
}

// stampingVolume is an Adopted volume whose walk has not finished — the state a
// volume is actually in partway through the node agent's walk. Used only to prove
// Evaluate's Ready guard fires ahead of, and independently of, the StampIncomplete
// guard.
func stampingVolume(name string) *v1alpha1.LocalVolume {
	lv := swaptest.AdoptedVolume(name)
	lv.Status.Phase = v1alpha1.VolumePhaseStamping
	lv.Status.StampCompletedAt = nil
	return lv
}

// nativeVolume models a Provenance: Native volume, which never walks and so never
// carries stampCompletedAt. Built from scratch rather than by mutating
// swaptest.AdoptedVolume(), whose stampCompletedAt is exactly the field a real Native
// volume never has — deriving from it would leave this one field-copy away from
// modelling a state that cannot occur.
func nativeVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         swaptest.TestNode,
			PoolName:       swaptest.TestPoolName,
			Path:           swaptest.TestPoolPath + "/" + name,
			RequestedBytes: 1 << 30,
			Provenance:     v1alpha1.ProvenanceNative,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase: v1alpha1.VolumePhaseReady,
		},
	}
}

// cleanupRecord models a legacy-GC record occupying this volume name, matching
// exactly what the GC reconciler creates rather than LegacyCleanup set on an
// otherwise-adopted fixture. Evaluate must never reach the Adopted/Ready guards for
// one: RefusalCleanupRecord has to fire first, or an operator who mistakenly
// annotates a GC record is told "NotAdopted" instead of the truth.
func cleanupRecord(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            swaptest.TestNode,
			PoolName:          swaptest.TestPoolName,
			Path:              swaptest.TestPoolPath + "/" + name,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			Provenance:        v1alpha1.ProvenanceNative,
			QuotaMode:         v1alpha1.QuotaModeAccount,
			LegacyCleanup:     true,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase: v1alpha1.VolumePhaseReady,
		},
	}
}

// withSwapCompleted is swaptest.WithSwap plus completedAt, and-- the
// claim snapshot CLEARED rather than left behind. A fixture that set
// completedAt while leaving the snapshot in place would model a
// LocalVolume this codebase's own reconciler never produces, since
// StepComplete writes both changes in the same pass.
func withSwapCompleted(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = swaptest.WithSwap(lv)
	completed := metav1.Now()
	lv.Spec.Swap.CompletedAt = &completed
	lv.Spec.Swap.Claim = nil
	return lv
}

// withSwapAnnotation copies the swap trigger onto pv -- used ONLY to
// model the failure mode, an already-migrated replacement PV that
// somehow still carries (or was made to carry) the trigger, so
// RefusalNotLegacy has a state that actually exercises it.
func withSwapAnnotation(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	pv = pv.DeepCopy()
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationSwap] = "true"
	return pv
}

// foreignBoundClaim is a claim at the tenant's namespace/name that some OTHER
// producer created and that the BINDER has since bound to pvName.
func foreignBoundClaim(ns, name, pvName string) *corev1.PersistentVolumeClaim {
	pvc := swaptest.BoundClaim(ns, name, pvName)
	pvc.Annotations = map[string]string{annBoundByController: "yes"}
	return pvc
}

// ourRecreatedBoundClaim is what step 5's claim looks like once the binder has
// finished with it: swaptest.BoundClaim's shape plus bind-completed and nothing
// else.
func ourRecreatedBoundClaim(ns, name, pvName string) *corev1.PersistentVolumeClaim {
	pvc := swaptest.BoundClaim(ns, name, pvName)
	pvc.Annotations = map[string]string{"pv.kubernetes.io/bind-completed": "yes"}
	return pvc
}
