// SPDX-License-Identifier: Apache-2.0

// Package swap decides the Tier 3 swap: Evaluate derives the next Step
// for an adopted volume's legacy hostPath/local PersistentVolume and its
// PVC from observed state, and BuildReplacement/BuildRecreatedClaim
// construct the CSI equivalents, without moving any data. It builds; it
// does not apply -- internal/controller/swap drives the sequence and
// performs the API calls.
package swap

import (
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	storagehelpers "k8s.io/component-helpers/storage/volume"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
)

// AnnotationSwap is the trigger, on the legacy PersistentVolume. Presence is what
// matters, not value, so there is no wrong value to mistype.
const AnnotationSwap = "localvolume.k8s.maxf.dev/swap"

// AnnotationSwappedAt is stamped on the REPLACEMENT PersistentVolume when
// the swap completes, mirroring adoption.AnnotationAdoptedAt.
const AnnotationSwappedAt = "localvolume.k8s.maxf.dev/swapped-at"

// Step is what to DO next for one volume. There is deliberately no step counter:
// Evaluate derives the step from observed state on every pass, because a recorded
// counter is a second source of truth that can disagree with the cluster.
type Step string

const (
	// StepIgnore means this volume is not mid-swap and nothing asked for
	// one. Silent by design.
	StepIgnore Step = "Ignore"

	// StepRefuse means a swap was requested and cannot proceed. Evented
	// and counted.
	StepRefuse Step = "Refuse"

	// StepCapture verifies or applies Retain, then records the tenant's PVC and PV
	// in spec.swap. Nothing destructive has happened yet.
	StepCapture Step = "Capture"

	// StepDeleteClaim deletes the tenant's PVC, preconditioned on the captured UID.
	StepDeleteClaim Step = "DeleteClaim"

	// StepDeleteVolume deletes the legacy PV, preconditioned on the captured UID.
	StepDeleteVolume Step = "DeleteVolume"

	// StepCreateReplacement creates the CSI PV with its claimRef pre-bound. THIS IS
	// THE STEP THAT CLOSES THE WINDOW in which no PV exists and the delete guard
	// would otherwise allow a delete.
	StepCreateReplacement Step = "CreateReplacement"

	// StepRecreateClaim replays the tenant's PVC from the snapshot.
	StepRecreateClaim Step = "RecreateClaim"

	// StepComplete is the last pass: refresh spec.claim's UID, stamp
	// swapped-at, and clear the snapshot.
	StepComplete Step = "Complete"

	// StepWait means the sequence is mid-flight and the next move belongs
	// to something else -- a terminating PVC, or a PV not yet bound. It
	// is NOT a refusal: nothing is wrong.
	StepWait Step = "Wait"
)

// Refusal names why a requested swap cannot proceed.
type Refusal string

const (
	// RefusalNotAdopted means the volume was not adopted, so there is no
	// legacy object pair to swap.
	RefusalNotAdopted Refusal = "NotAdopted"

	// RefusalCleanupRecord means this is a legacy-GC cleanup record,
	// which describes a directory being erased rather than a volume to
	// serve.
	RefusalCleanupRecord Refusal = "CleanupRecord"

	// RefusalNotReady means the volume is not Ready.
	RefusalNotReady Refusal = "NotReady"

	// RefusalStampIncomplete means the adoption walk has not finished, so
	// the tree is not fully stamped and reported usage is incomplete by
	// definition. Swapping here would hand CSI a volume whose usage is
	// known to be wrong.
	RefusalStampIncomplete Refusal = "StampIncomplete"

	// RefusalClaimInUse means a pod still references the PVC. Scaling the
	// -- scaling the workload down -- is the operator's, and this is the
	// gate that says so. Issuing the delete anyway is how a PVC wedges in
	// Terminating, which is the Evicted-pods trap.
	RefusalClaimInUse Refusal = "ClaimInUse"

	// RefusalNoStorageClass means the captured claim names a StorageClass that does
	// not exist, so the replacement PV's reclaim policy cannot be resolved. Declared
	// here with the rest of the vocabulary but produced only by capture(), whose
	// caller has the StorageClass list Evaluate's signature lacks.
	RefusalNoStorageClass Refusal = "NoStorageClass"

	// RefusalNotLegacy means the PV is already a CSI volume for this
	// driver, so there is nothing to swap.
	RefusalNotLegacy Refusal = "NotLegacy"

	// RefusalPoolMissing means the pool named by spec.poolName does not exist, so
	// the replacement PV's spec.nodeAffinity cannot be built without guessing the
	// node identity key. Falling back to the default key would be wrong in two
	// directions: usually the affinity matches no node and every pod goes Pending,
	// but where some unrelated node's hostname equals the identity value it pins the
	// volume to a machine holding none of its data.
	RefusalPoolMissing Refusal = "PoolMissing"

	// RefusalSwapNoClaim means capture() reached StepCapture with claim == nil: the
	// volume names no PersistentVolumeClaim, or the one it names does not exist.
	// Declared here but produced only by capture(), since Evaluate's row-0 branch
	// returns StepCapture without ever examining claim.
	RefusalSwapNoClaim Refusal = "SwapNoClaim"

	// RefusalForeignClaim means the PersistentVolumeClaim at the recorded namespace
	// and name is not this swap's. Before capture, it is bound to another volume.
	// Until the replacement PV exists, it is not the captured claim, or the captured
	// claim has been bound to another volume: deleting it could delete that volume's
	// data. Afterwards, it is bound to the replacement but this reconciler did not
	// create it: completing against it would clear the snapshot and discard the
	// tenant's captured labels and annotations permanently.
	RefusalForeignClaim Refusal = "ForeignClaim"
)

// AllRefusals lists every Refusal constant above, in declaration order. Kept next
// to the const block rather than hand-listed in a test, because a list living
// elsewhere is what let RefusalSwapNoClaim's bare-string predecessor go unnoticed.
var AllRefusals = []Refusal{
	RefusalNotAdopted,
	RefusalCleanupRecord,
	RefusalNotReady,
	RefusalStampIncomplete,
	RefusalClaimInUse,
	RefusalNoStorageClass,
	RefusalNotLegacy,
	RefusalPoolMissing,
	RefusalSwapNoClaim,
	RefusalForeignClaim,
}

// Verdict is Evaluate's answer for one volume.
type Verdict struct {
	Step    Step
	Refusal Refusal
	Message string

	// Pods names the pods still holding the claim, on RefusalClaimInUse. Named
	// rather than counted: "3 pods" sends an operator looking, a list tells them
	// what to scale down.
	Pods []string
}

// ClaimName resolves which PersistentVolumeClaim a caller must fetch before
// calling Evaluate.
func ClaimName(volume *v1alpha1.LocalVolume) (namespace, name string, ok bool) {
	if volume.Spec.Swap != nil && volume.Spec.Swap.Claim != nil {
		return volume.Spec.Swap.Claim.Namespace, volume.Spec.Swap.Claim.Name, true
	}
	if volume.Spec.Claim != nil {
		return volume.Spec.Claim.Namespace, volume.Spec.Claim.Name, true
	}
	return "", "", false
}

// legacySource reports whether pv is a legacy hostPath/local volume rather than a
// CSI volume for this driver, decided by the volume's SOURCE and never by an
// annotation: an annotation can be copied onto a new object, a source cannot.
func legacySource(pv *corev1.PersistentVolume) bool {
	if pv == nil {
		return true
	}
	return !(pv.Spec.CSI != nil && pv.Spec.CSI.Driver == csi.DriverName)
}

// Triggered reports whether pv asks to be swapped: AnnotationSwap present,
// regardless of value. Exported: internal/controller/swap's Reconcile and
// Collector both call it.
func Triggered(pv *corev1.PersistentVolume) bool {
	if pv == nil {
		return false
	}
	_, ok := pv.GetAnnotations()[AnnotationSwap]
	return ok
}

// boundByBinder reports whether claim reached its current Spec.VolumeName by the
// BINDER's write rather than by carrying that field from its own create call.
func boundByBinder(claim *corev1.PersistentVolumeClaim) bool {
	_, ok := claim.GetAnnotations()[annBoundByController]
	return ok
}

// podsUsing returns the names of every pod in pods, IN namespace, whose spec
// references claimName, sorted for a deterministic message and test.
func podsUsing(pods []corev1.Pod, namespace, claimName string) []string {
	var names []string
	for i := range pods {
		if pods[i].Namespace != namespace {
			continue
		}
		for _, v := range pods[i].Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
				names = append(names, pods[i].Name)
				break
			}
		}
	}
	sort.Strings(names)
	return names
}

// boundElsewhere reports whether claim names a PersistentVolume other than volume's.
// The binder writes spec.volumeName once and nothing changes it, so a claim for which
// this holds belongs to that other volume for good.
func boundElsewhere(volume *v1alpha1.LocalVolume, claim *corev1.PersistentVolumeClaim) bool {
	return claim.Spec.VolumeName != "" && claim.Spec.VolumeName != volume.Name
}

// captured reports whether claim is the very object the swap snapshotted, rather than
// one recreated under its namespace and name.
func captured(swap *v1alpha1.SwapSpec, claim *corev1.PersistentVolumeClaim) bool {
	return swap.Claim != nil && string(claim.UID) == swap.Claim.UID
}

// PreconditionFailure checks the row-0 preconditions — Adopted, not a legacyCleanup
// record, Ready, walk complete — against volume. bad is false when all hold.
// Exported: internal/controller/swap's Collector calls it too.
func PreconditionFailure(volume *v1alpha1.LocalVolume) (refusal Refusal, message string, bad bool) {
	if volume.Spec.LegacyCleanup {
		return RefusalCleanupRecord,
			"this LocalVolume is a legacy-GC cleanup record, describing a directory " +
				"being erased rather than a volume to serve; it cannot be swapped",
			true
	}
	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		return RefusalNotAdopted,
			fmt.Sprintf(
				"volume provenance is %q, not Adopted; there is no legacy object pair to swap",
				volume.Spec.Provenance),
			true
	}
	if volume.Status.Phase != v1alpha1.VolumePhaseReady {
		return RefusalNotReady,
			fmt.Sprintf("volume phase is %q, not Ready", volume.Status.Phase),
			true
	}
	if volume.Status.StampCompletedAt == nil {
		return RefusalStampIncomplete,
			"the adoption walk has not finished (status.stampCompletedAt is nil); swapping " +
				"now would hand CSI a volume whose usage is known to be incomplete",
			true
	}
	return "", "", false
}

// Evaluate decides the next step for one volume mid-swap.
func Evaluate(
	volume *v1alpha1.LocalVolume,
	pv *corev1.PersistentVolume,
	claim *corev1.PersistentVolumeClaim,
	pods []corev1.Pod,
) Verdict {
	swap := volume.Spec.Swap

	// THE ROW ORDER IS THE SAFETY ARGUMENT: every guard runs only once every guard
	// before it has passed, and the first match returns. This is an ordered
	// sequence, not a switch on a computed state.

	// The swap already finished, and completing clears the snapshot at the same
	// time, so there is nothing left to act on.
	if swap != nil && swap.CompletedAt != nil {
		return Verdict{
			Step:    StepIgnore,
			Message: "the swap already completed; nothing more to do",
		}
	}

	// Nothing requested: no spec.swap in flight, and the PV named after
	// this volume (if any) carries no trigger.
	requested := swap != nil || Triggered(pv)
	if !requested {
		return Verdict{Step: StepIgnore}
	}

	// Preconditions are evaluated on EVERY pass a swap is requested, not only when
	// it is first triggered, so a volume that drifts out of one mid-sequence is
	// caught rather than driven through the remaining steps.
	if refusal, message, bad := PreconditionFailure(volume); bad {
		if swap == nil {
			return Verdict{Step: StepRefuse, Refusal: refusal, Message: message}
		}
		return Verdict{
			Step: StepWait,
			Message: fmt.Sprintf(
				"a swap is in flight but the volume no longer satisfies its preconditions "+
					"(%s: %s); waiting rather than refusing, because refusing here could "+
					"strand a volume already past StepDeleteVolume with nothing watching it",
				refusal, message),
		}
	}

	if swap == nil {
		// Row 0: requested but not yet captured. Legacy vs replacement is the PV's
		// SOURCE, never the annotation, because metadata is copied onto the
		// replacement by allowlist and a stray copy of the trigger must not re-fire.
		if !legacySource(pv) {
			return Verdict{
				Step:    StepRefuse,
				Refusal: RefusalNotLegacy,
				Message: "the PV named after this volume is already a CSI volume for this " +
					"driver; there is nothing legacy left to swap",
			}
		}
		if claim != nil && boundElsewhere(volume, claim) {
			return Verdict{
				Step:    StepRefuse,
				Refusal: RefusalForeignClaim,
				Message: fmt.Sprintf(
					"PersistentVolumeClaim %s/%s is the claim recorded for this volume, but it is "+
						"bound to PersistentVolume %q: it was recreated since. The swap deletes the "+
						"claim it captures, so capturing this one would put that volume's data at "+
						"risk. Nothing has been changed; remove the %s annotation to withdraw the "+
						"request",
					claim.Namespace, claim.Name, claim.Spec.VolumeName, AnnotationSwap),
			}
		}
		return Verdict{
			Step: StepCapture,
			Message: "the PV carries the swap trigger; capturing the claim and PV before " +
				"anything destructive happens",
		}
	}

	// swap != nil: mid-flight, rows 1-5.
	if claim != nil {
		// A PVC carrying a DeletionTimestamp is on its way out, not gone. Reading it
		// as the delete-the-PV row would delete the PV out from under a claim that
		// has not finished releasing.
		if !claim.DeletionTimestamp.IsZero() {
			return Verdict{
				Step: StepWait,
				Message: "the claim carries a deletionTimestamp and has not finished " +
					"releasing; the next move belongs to the apiserver, not this reconciler",
			}
		}

		if !legacySource(pv) {
			// Row 5 candidate: the PV is the replacement. The pass right after
			// StepRecreateClaim meets a claim that exists, is not terminating and is
			// NOT YET BOUND — the ordinary aftermath of row 4, not an edge case,
			// because the claim it creates carries Spec.VolumeName from its first
			// write while Status.Phase reaches Bound only on the binder's later one.
			if claim.Status.Phase == corev1.ClaimBound && claim.Spec.VolumeName == pv.Name {
				// The two conjuncts establish that A claim of this namespace/name is
				// bound to THIS PV. They do not establish that it is OUR claim.
				if boundByBinder(claim) {
					return Verdict{
						Step:    StepRefuse,
						Refusal: RefusalForeignClaim,
						Message: fmt.Sprintf(
							"PersistentVolumeClaim %s/%s is bound to the replacement PV but "+
								"was NOT created by this swap: it carries %s, which the binder "+
								"writes only when the binder itself set spec.volumeName, and the "+
								"claim this swap recreates already names the volume. Completing "+
								"here would clear spec.swap.claim and lose the tenant's captured "+
								"labels and annotations, so the swap stops instead and the "+
								"snapshot is kept. See https://localvolume.k8s.maxf.dev/docs/runbooks/migration/, "+
								"\"a foreign PersistentVolumeClaim took the tenant's name\"",
							claim.Namespace, claim.Name, annBoundByController),
					}
				}
				return Verdict{
					Step: StepComplete,
					Message: "the claim is bound to the replacement CSI PV; refreshing " +
						"spec.claim, stamping swapped-at and clearing the snapshot",
				}
			}
			// A claim with VolumeName still empty was never written by row 4: row 4
			// writes VolumeName at create time, so its own output passes through the
			// state above with only Status.Phase pending. Something else created this.
			return Verdict{
				Step: StepWait,
				Message: "the replacement CSI PV exists and the claim exists, but is not " +
					"yet bound to it; waiting for the binder to catch up",
			}
		}

		// Row 1. The one claim the swap may delete is the one it captured, and only
		// while no other volume has it. An uncaptured claim is refused even when it is
		// still unbound and so holds no data: it is somebody's live object, the snapshot
		// does not describe it, and the binder can give it a volume at any moment.
		if !captured(swap, claim) || boundElsewhere(volume, claim) {
			binding := "not bound to any volume"
			if claim.Spec.VolumeName != "" {
				binding = fmt.Sprintf("bound to PersistentVolume %q", claim.Spec.VolumeName)
			}
			return Verdict{
				Step:    StepRefuse,
				Refusal: RefusalForeignClaim,
				Message: fmt.Sprintf(
					"PersistentVolumeClaim %s/%s (uid %s, %s) is not the claim this swap captured, or "+
						"was bound to another volume after it was captured. The swap will not delete "+
						"it and keeps its snapshot. It continues once no claim of that name exists; "+
						"deleting the claim deletes its volume's data if that volume's reclaimPolicy "+
						"is Delete. See https://localvolume.k8s.maxf.dev/docs/runbooks/migration/, "+
						"\"a foreign PersistentVolumeClaim took the tenant's name\"",
					claim.Namespace, claim.Name, claim.UID, binding),
			}
		}
		// Refuse BEFORE issuing the delete — a delete issued while something still
		// references the claim is exactly how a PVC wedges in Terminating.
		if names := podsUsing(pods, claim.Namespace, claim.Name); len(names) > 0 {
			return Verdict{
				Step:    StepRefuse,
				Refusal: RefusalClaimInUse,
				Message: fmt.Sprintf(
					"%d pod(s) still reference the claim; scale the workload down before "+
						"the swap can proceed", len(names)),
				Pods: names,
			}
		}
		return Verdict{
			Step:    StepDeleteClaim,
			Message: "no pod references the claim; deleting it",
		}
	}

	// claim == nil: rows 2-4.
	if pv == nil {
		return Verdict{
			Step: StepCreateReplacement,
			Message: "the legacy PV is gone and the claim is gone; creating the " +
				"replacement CSI PV",
		}
	}
	if !legacySource(pv) {
		return Verdict{
			Step: StepRecreateClaim,
			Message: "the replacement CSI PV exists with no claim; recreating the claim " +
				"from the snapshot",
		}
	}
	return Verdict{
		Step: StepDeleteVolume,
		Message: "the claim is gone and the legacy PV remains; deleting it, preconditioned " +
			"on the captured PV UID",
	}
}

// ClaimClassName resolves the StorageClass a claim names the way upstream does:
// the deprecated storage-class annotation is preferred over spec.storageClassName.
// The adoption population's older claims carry only the annotation, and the
// DefaultStorageClass plugin does not populate the field for them, so reading the
// field alone resolves the wrong reclaim policy.
func ClaimClassName(claim *corev1.PersistentVolumeClaim) string {
	return storagehelpers.GetPersistentVolumeClaimClass(claim)
}
