// SPDX-License-Identifier: Apache-2.0

// Package retained decides what reclamation means for one volume: for a
// volume whose PVC is deleted and whose PersistentVolume nothing will
// delete -- under reclaimPolicy Retain, or under Delete on a PV this
// driver did not provision -- Evaluate's Verdict says whether to mark or
// clear retained, and how spec.claim should follow the claim the PV is
// bound to. internal/controller/retained applies the verdict.
package retained

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
)

// Action is what the reconciler does with a verdict.
type Action string

const (
	// ActionStandDown: this volume is mid-swap or is a legacy-GC cleanup
	// record. Write nothing, not even a clear.
	ActionStandDown Action = "StandDown"
	// ActionHold: the mark already matches the PV, or the PV is absent.
	// Write nothing to status. Verdict.Claim may still ask for a
	// spec.claim refresh.
	ActionHold Action = "Hold"
	// ActionMark: the PV is Released under Retain and the volume is not
	// yet marked. Write retainedAt (now) and Verdict.FormerClaim.
	ActionMark Action = "Mark"
	// ActionClear: the PV is present and not Released-under-Retain, and
	// the volume is marked. Null both fields. Verdict.Claim may also ask
	// for a spec.claim refresh -- the rebind case.
	ActionClear Action = "Clear"
)

// Verdict is Evaluate's answer.
type Verdict struct {
	Action Action

	// Claim is the desired spec.claim, non-nil ONLY when spec.claim must
	// change: the PV is Bound to a claim (claimRef with a UID) that
	// differs from spec.claim in namespace, name or UID. Nil
	// means leave spec.claim alone. Independent of Action.
	Claim *v1alpha1.ClaimRef

	// FormerClaim is what ActionMark writes to status.formerClaim. Nil
	// when neither the PV's claimRef nor spec.claim carried a usable
	// namespace and name (the fallback chain); the mark is then
	// retainedAt alone. Meaningful only when Action is ActionMark.
	FormerClaim *v1alpha1.ClaimRef

	// Message names the reason, for the event and the log.
	Message string
}

// Foreign reports whether pv was provisioned by something other than
// this driver: no CSI source at all (upstream local-path-provisioner's
// hostPath PVs), or a CSI source naming another driver. The same test
// internal/policy/swap makes to tell a legacy PV from the replacement it
// builds.
func Foreign(pv *corev1.PersistentVolume) bool {
	return pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csi.DriverName
}

// Retained is the predicate: the
// PV is Released AND either its reclaim policy is Retain, or it is
// Delete on a PV this driver did NOT provision. Released under Delete on
// OUR OWN PV is the in-flight DeleteVolume path, not retention.
func Retained(pv *corev1.PersistentVolume) bool {
	if pv.Status.Phase != corev1.VolumeReleased {
		return false
	}
	switch pv.Spec.PersistentVolumeReclaimPolicy {
	case corev1.PersistentVolumeReclaimRetain:
		return true
	case corev1.PersistentVolumeReclaimDelete:
		return Foreign(pv)
	}
	return false
}

// SwapInFlight restates the delete guard's swap row: a snapshot
// present, completedAt unset. It is spelled out here rather than imported
// from internal/controller/webhook so this package depends on nothing that
// links a webhook server. Nothing compares the two: change this together
// with ValidateDelete in internal/controller/webhook/localvolume.go.
func SwapInFlight(volume *v1alpha1.LocalVolume) bool {
	return volume.Spec.Swap != nil && volume.Spec.Swap.CompletedAt == nil
}

// Evaluate decides what the controller writes. pv may be nil.
func Evaluate(volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume) Verdict {
	// Both halves. The cleanup record first, for the reason
	// internal/policy/swap's PreconditionFailure checks it first: a record is
	// never a volume with a claim to lose, and saying "mid-swap" about
	// one would name the wrong reason.
	if volume.Spec.LegacyCleanup {
		return Verdict{
			Action:  ActionStandDown,
			Message: "this LocalVolume is a legacy-GC cleanup record; it describes a directory being erased, never a retained volume",
		}
	}
	if SwapInFlight(volume) {
		return Verdict{
			Action: ActionStandDown,
			Message: "a Tier 3 swap is in flight (spec.swap present, completedAt unset); between " +
				"the claim deletion and the PV deletion the legacy PV is Released under the patched Retain, and " +
				"a mark there would make the swap wait forever for a Ready that cannot return",
		}
	}

	if pv == nil {
		return Verdict{
			Action: ActionHold,
			Message: fmt.Sprintf("no PersistentVolume named %s; holding the current mark -- an admin "+
				"deleting a Released PV and keeping the data is the moment this record becomes the "+
				"only evidence of ownership", volume.Name),
		}
	}

	marked := volume.Status.RetainedAt != nil
	if Retained(pv) {
		if marked {
			return Verdict{Action: ActionHold, Message: "already marked retained; nothing to write"}
		}
		former := formerClaimFor(volume, pv)
		var message string
		if Foreign(pv) {
			message = fmt.Sprintf("PersistentVolume %s is Released under reclaimPolicy %s and was not "+
				"provisioned by this driver; its claim is gone and this record holds its data; marking retained",
				pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
		} else {
			message = fmt.Sprintf("PersistentVolume %s is Released under reclaimPolicy %s; marking retained",
				pv.Name, pv.Spec.PersistentVolumeReclaimPolicy)
		}
		if former != nil {
			message += fmt.Sprintf(" (former claim %s/%s)", former.Namespace, former.Name)
		} else {
			message += " (no usable claim reference to snapshot; formerClaim left unset)"
		}
		return Verdict{Action: ActionMark, FormerClaim: former, Message: message}
	}

	verdict := Verdict{Action: ActionHold, Message: fmt.Sprintf("PersistentVolume %s is %s under %s; not retained",
		pv.Name, pv.Status.Phase, pv.Spec.PersistentVolumeReclaimPolicy)}
	if marked {
		verdict.Action = ActionClear
		verdict.Message = fmt.Sprintf("PersistentVolume %s left Released (now %s under %s); clearing the retained mark",
			pv.Name, pv.Status.Phase, pv.Spec.PersistentVolumeReclaimPolicy)
	}
	// Stated generally: spec.claim mirrors the PV's bound claim.
	// A Bound PV always carries a claimRef with a UID (kube-controller-
	// manager's bind writes both), and only a UID-bearing ref names a
	// claim that actually exists.
	if bound := boundClaimOf(pv); bound != nil && !claimEqual(volume.Spec.Claim, bound) {
		verdict.Claim = bound
		verdict.Message += fmt.Sprintf("; spec.claim now %s/%s (uid %s)", bound.Namespace, bound.Name, bound.UID)
	}
	return verdict
}

// formerClaimFor is the fallback chain: the PV's claimRef when it
// carries a namespace and a name, else spec.claim when it does, else nil.
// Both fields are MinLength=1 on the CRD, so anything less would be
// rejected by the apiserver and the mark would fail forever.
func formerClaimFor(volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume) *v1alpha1.ClaimRef {
	if ref := pv.Spec.ClaimRef; ref != nil && ref.Namespace != "" && ref.Name != "" {
		return &v1alpha1.ClaimRef{Namespace: ref.Namespace, Name: ref.Name, UID: string(ref.UID)}
	}
	if c := volume.Spec.Claim; c != nil && c.Namespace != "" && c.Name != "" {
		return c.DeepCopy()
	}
	return nil
}

// boundClaimOf returns the claim a Bound PV is bound to, or nil when the
// PV is not Bound or its claimRef is not a completed binding.
func boundClaimOf(pv *corev1.PersistentVolume) *v1alpha1.ClaimRef {
	if pv.Status.Phase != corev1.VolumeBound {
		return nil
	}
	ref := pv.Spec.ClaimRef
	if ref == nil || ref.UID == "" || ref.Namespace == "" || ref.Name == "" {
		return nil
	}
	return &v1alpha1.ClaimRef{Namespace: ref.Namespace, Name: ref.Name, UID: string(ref.UID)}
}

func claimEqual(a, b *v1alpha1.ClaimRef) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Namespace == b.Namespace && a.Name == b.Name && a.UID == b.UID
}
