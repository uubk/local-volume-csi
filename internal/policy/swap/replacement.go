// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/policy/legacygc"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// This file builds the two objects the swap CREATES. Like evaluate.go it holds no
// side effects, so the shape of a replacement is testable without an apiserver.

// annBoundByController is component-helpers' AnnBoundByController, named once here
// because two rules in this package turn on it: this file drops it from the
// replayed snapshot, and boundByBinder (evaluate.go) reads its ABSENCE as proof a
// bound claim is one BuildRecreatedClaim produced.
const annBoundByController = "pv.kubernetes.io/bound-by-controller"

// bindingControlAnnotations are the captured claim's annotations that must NOT be
// replayed onto the recreated claim: records the control plane wrote about a
// binding to an object that no longer exists. Package-private: the exported
// accessor BindingControlAnnotations is what lets internal/controller/swap's
// envtest suite check a live recreated claim against this same list rather than a
// second copy that could drift from it.
var bindingControlAnnotations = []string{
	// AnnBindCompleted. Upstream's syncClaim dispatches on this annotation and
	// nothing else, and syncBoundClaim then compares the volume's claimRef UID
	// against the claim's and moves a mismatch to the terminal Lost phase.
	"pv.kubernetes.io/bind-completed",

	// AnnBoundByController. Upstream writes it only when it had to set
	// spec.volumeName itself, which is never true for a claim BuildRecreatedClaim
	// produces — so replaying it asserts the opposite of what happened.
	annBoundByController,
}

// BindingControlAnnotations returns the captured claim's annotations that must
// NOT be replayed onto the recreated claim. It returns a copy: the list is a
// correctness invariant of the swap path, not a knob.
func BindingControlAnnotations() []string { return slices.Clone(bindingControlAnnotations) }

// Two further annotations — the selected-node and storage-provisioner keys — were
// examined and deliberately NOT listed: nothing reachable shows either changing an
// outcome for a claim this file creates.

// BuildReplacement constructs the replacement CSI PersistentVolume for volume,
// placed by pool. The caller must have established that volume.Spec.Swap, its
// Claim, and pool are all non-nil; Reconcile's StepCreateReplacement branch is the
// only caller and checks all three.
func BuildReplacement(volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool) *corev1.PersistentVolume {
	snapshot := volume.Spec.Swap.Claim

	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			// LocalVolume.Name == PersistentVolume.Name is an invariant, and two live
			// consumers depend on it by name alone: ValidateDelete, deciding whether a
			// LocalVolume delete destroys live data, and Reconcile's own PV Get.
			Name: volume.Name,

			// THE ALLOWLIST, with exactly one entry: start from empty and add only what
			// this driver itself needs. Nothing in this tree reads any other annotation
			// off a CSI PersistentVolume of this driver.
			Annotations: map[string]string{
				legacygc.AnnotationProvisionedBy: csi.DriverName,
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					// legacySource (evaluate.go) decides "legacy vs replacement" on
					// exactly this field pair, never on an annotation.
					Driver: csi.DriverName,

					// ownedVolume and NodeGetVolumeStats resolve the handle by object
					// name, so any other value makes every NodePublishVolume and
					// NodeGetVolumeStats for this volume fail NotFound.
					VolumeHandle: volume.Name,

					// VolumeAttributes stays nil, as it is for a natively provisioned
					// PV: it lands in spec.csi.volumeAttributes, an operator can edit
					// it, and it comes back on NodePublishVolume.
				},
			},

			// From the CR, not from the captured claim's request: expansion works by
			// changing spec.requestedBytes, so the CR is the current size where the
			// snapshot is the size at capture.
			Capacity: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(volume.Spec.RequestedBytes, resource.BinarySI),
			},

			// From the captured claim, and NOTHING UPSTREAM CHECKS THAT.
			// checkVolumeSatisfyClaim runs only in the claimRef == nil branch, and this
			// object pre-binds claimRef below — so a claim naming this volume takes the
			// sibling branch, which binds unconditionally with no satisfaction check.
			AccessModes:      append([]corev1.PersistentVolumeAccessMode(nil), snapshot.Spec.AccessModes...),
			VolumeMode:       volumeModeFrom(snapshot.Spec.VolumeMode),
			StorageClassName: stringFrom(snapshot.Spec.StorageClassName),

			// Resolved at capture rather than here, so the swap cannot change meaning
			// if an admin edits the class mid-sequence. The API field is a string so an
			// unknown future value cannot break decoding of a stored object, which makes
			// this the conversion site.
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimPolicy(volume.Spec.Swap.ReclaimPolicy),

			// PRE-BOUND, AND WITHOUT A UID, so the claimRef reserves the volume for one
			// namespace/name and binds to whichever object next takes it:
			// IsVolumeBoundToClaim rejects any differing name or namespace and skips the
			// UID comparison entirely when ClaimRef.UID is "". A UID could not be
			// supplied anyway, since the claim does not exist yet.
			ClaimRef: &corev1.ObjectReference{
				Kind:       "PersistentVolumeClaim",
				APIVersion: "v1",
				Namespace:  snapshot.Namespace,
				Name:       snapshot.Name,
			},

			// Built from the pool and the CR rather than copied from the legacy PV's own
			// term, so a swapped PV is shaped like a natively provisioned one — the same
			// topology external-provisioner writes for a native volume.
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key:      pools.KeyFor(pool),
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{volume.Spec.NodeID},
						}},
					}},
				},
			},

			// MountOptions is deliberately absent: rejectMountFlags refuses a non-empty
			// mount_flags outright, so a replacement carrying them would fail every
			// NodePublishVolume for this volume.
		},
	}
}

// BuildRecreatedClaim constructs the replayed PersistentVolumeClaim from the
// captured snapshot. The caller must have established that volume.Spec.Swap and
// its Claim are both non-nil; Reconcile's StepRecreateClaim branch is the only
// caller and checks both.
func BuildRecreatedClaim(volume *v1alpha1.LocalVolume) *corev1.PersistentVolumeClaim {
	snapshot := volume.Spec.Swap.Claim

	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: snapshot.Namespace,
			Name:      snapshot.Name,

			// Replayed whole: ClaimSnapshot types Labels and Annotations precisely so
			// "recreate the tenant's object verbatim" is a checkable claim, and a
			// tenant's selectors and tooling keys live in both.
			Labels:      copyStrings(snapshot.Labels),
			Annotations: filterAnnotations(snapshot.Annotations),

			// Nothing else. The snapshot's UID identifies the deleted claim, and it
			// captures no resourceVersion or finalizers — the apiserver puts the
			// pvc-protection finalizer back on its own.
		},

		// Deep-copied because the SwapSpec this reads from is part of the LocalVolume
		// the caller may go on to update.
		Spec: *snapshot.Spec.DeepCopy(),
	}

	// Assigning VolumeName is what makes the binding happen at all, not merely what
	// makes it tidy. Upstream's empty-VolumeName branch consults IsDelayBindingMode,
	// and WaitForFirstConsumer is mandatory for this driver's StorageClass, so an
	// empty value would leave the claim waiting for a pod to be scheduled.
	claim.Spec.VolumeName = volume.Name

	return claim
}

// filterAnnotations copies annotations, dropping every entry in
// bindingControlAnnotations. See that variable's doc for why the claim
// side filters by denylist where the PV side builds by allowlist.
func filterAnnotations(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	for _, forbidden := range bindingControlAnnotations {
		delete(out, forbidden)
	}
	return out
}

// copyStrings copies a label map so the object built from a snapshot does
// not alias the LocalVolume the caller still holds.
func copyStrings(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// volumeModeFrom returns a fresh pointer to the same mode, so the PV does
// not alias the LocalVolume's stored snapshot.
func volumeModeFrom(mode *corev1.PersistentVolumeMode) *corev1.PersistentVolumeMode {
	if mode == nil {
		return nil
	}
	copied := *mode
	return &copied
}

// stringFrom dereferences an optional string. A claim naming no StorageClass is an
// ordinary shape here, and the empty string is what a PV with no class carries.
func stringFrom(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
