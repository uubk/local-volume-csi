// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// LocalVolumeValidator refuses a LocalVolume delete while something is still using
// the volume: deleting one is the explicit "destroy this data" action.
type LocalVolumeValidator struct {
	Reader client.Reader
}

var _ admission.CustomValidator = &LocalVolumeValidator{}

// ValidateCreate refuses an Adopted volume created directly into Enforce, and
// refuses an unrecognised enforcement label value on ANY create, Native ones
// included — the label check runs unconditionally, so a typo is reported the moment
// it is set rather than silently treated as Reject.
func (v *LocalVolumeValidator) ValidateCreate(
	_ context.Context, obj runtime.Object,
) (admission.Warnings, error) {
	volume, ok := obj.(*v1alpha1.LocalVolume)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolume, got %T", obj)
	}

	if _, err := enforcement.PolicyFor(volume.Labels); err != nil {
		return nil, err
	}
	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted ||
		volume.Spec.QuotaMode != v1alpha1.QuotaModeEnforce ||
		enforcement.Forced(volume.Labels) {
		return nil, nil
	}

	return nil, fmt.Errorf(
		"refusing to create adopted volume %s directly in Enforce: its tree has never "+
			"been measured, so bhard would be applied against usage nobody has read "+
			". Create it in Account mode and transition it once the walk "+
			"completes, or set the label %s=%s to state that you mean it",
		volume.Name, enforcement.Label, enforcement.PolicyForce)
}

// ValidateUpdate refuses one transition and nothing else: moving an ADOPTED volume
// from Account to Enforce while its measured usage does not actually fit.
func (v *LocalVolumeValidator) ValidateUpdate(
	_ context.Context, oldObj, newObj runtime.Object,
) (admission.Warnings, error) {
	oldVolume, ok := oldObj.(*v1alpha1.LocalVolume)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolume, got %T", oldObj)
	}
	newVolume, ok := newObj.(*v1alpha1.LocalVolume)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolume, got %T", newObj)
	}

	adopted := oldVolume.Spec.Provenance == v1alpha1.ProvenanceAdopted ||
		newVolume.Spec.Provenance == v1alpha1.ProvenanceAdopted
	if !adopted {
		return nil, nil
	}

	// Checked on every update to an adopted volume, not only on the
	// transition: a label carrying an unrecognised value must be refused
	// when it is SET, or the operator learns of the typo only when the
	// transition they then attempt is silently treated as Reject.
	if _, err := enforcement.PolicyFor(newVolume.Labels); err != nil {
		return nil, err
	}

	transitioning := oldVolume.Spec.QuotaMode != v1alpha1.QuotaModeEnforce &&
		newVolume.Spec.QuotaMode == v1alpha1.QuotaModeEnforce
	if !transitioning {
		return nil, nil
	}

	// The NEW object's status: a kubectl patch of spec carries the
	// stored status through admission unchanged, so this is what the
	// node last published.
	verdict := enforcement.Evaluate(
		enforcement.UsageFromStatus(newVolume), enforcement.LimitsFor(newVolume))
	if verdict.Allowed() {
		return nil, nil
	}

	// Force is consulted AFTER the verdict, not instead of it, and overrides only the
	// refusals that state a shortfall an operator can read before deciding. Returning
	// early on Forced() skipped the whole evaluation, qualifiers included — and
	// "the operator consented" is not true of a refusal that could only say
	// UsageNotFinal.
	forced := enforcement.Forced(newVolume.Labels)
	if forced && verdict.OverridableByForce() {
		return nil, nil
	}

	message := verdict.Message()
	if forced {
		// Said explicitly, because the alternative is an operator who
		// set the documented override, got refused anyway, and has to
		// guess whether the label was ignored, misspelt, or simply does
		// not do what they thought.
		message += fmt.Sprintf(
			". %s=%s does NOT override this: it overrides the usage comparison only, and "+
				"there is no usage to compare yet. Wait for the volume to reach phase "+
				"Ready and retry -- the label may stay set in the meantime",
			enforcement.Label, enforcement.PolicyForce)
	}
	return nil, fmt.Errorf(
		"refusing to enforce adopted volume %s: %s", newVolume.Name, message)
}

// ValidateDelete refuses while the backing PV is Bound, Available, or Pending with a
// claimRef already attached, and while a Tier 3 swap is in flight — the swap check
// runs first, for the reason its own comment gives.
func (v *LocalVolumeValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	volume, ok := obj.(*v1alpha1.LocalVolume)
	if !ok {
		return nil, fmt.Errorf("expected a LocalVolume, got %T", obj)
	}

	// AHEAD OF THE PV LOOKUP, because the whole point is a window in which there is no
	// PV to look up: the NotFound case below reads "nothing remains but our own record"
	// and allows, which is wrong for the interval between the legacy PV's deletion and
	// its CSI replacement, where the data is very much still on disk.
	if volume.Spec.Swap != nil && volume.Spec.Swap.CompletedAt == nil {
		return nil, fmt.Errorf(
			"refusing to delete LocalVolume %q: a Tier 3 swap is in flight (requested %s), and "+
				"between deleting the legacy PersistentVolume and creating its CSI replacement "+
				"there is no PV for the phase check below to read -- so this delete would run the "+
				"node-cleanup finalizer against live data. Wait for the swap to complete. If it is "+
				"abandoned, FIRST check that a PersistentVolume named %q exists ("+
				"kubectl get pv %s): if it does, remove the swap trigger annotation from it and "+
				"then clear spec.swap, in that order. IF IT DOES NOT, YOU ARE IN THAT EXACT "+
				"WINDOW -- clearing spec.swap there releases this guard and the next delete "+
				"erases the tenant's data, so do not clear it; recover the volume first "+
				"(https://localvolume.k8s.maxf.dev/docs/runbooks/migration/, \"If NO PV of that name exists\")",
			volume.Name, volume.Spec.Swap.RequestedAt.Format(time.RFC3339), volume.Name, volume.Name)
	}

	var pv corev1.PersistentVolume
	switch err := v.Reader.Get(ctx, client.ObjectKey{Name: volume.Name}, &pv); {
	case apierrors.IsNotFound(err):
		// Nothing remains but our own record.
		return nil, nil
	case err != nil:
		// Fail closed: an unreadable PV must not become an allowed delete.
		return nil, fmt.Errorf("reading PersistentVolume %q to decide whether %q may be deleted: %w",
			volume.Name, volume.Name, err)
	}

	switch {
	// The remediation named here must TERMINATE. Suggesting the operator clear the
	// PV's claimRef moves it to Available, straight into the next case, which
	// refuses it again — advice routing from one denial to another reads as a
	// supported procedure.
	case pv.Status.Phase == corev1.VolumeBound:
		return nil, fmt.Errorf(
			"refusing to delete LocalVolume %q: PersistentVolume %q is Bound, and deleting this "+
				"object destroys the data it describes. Delete the PersistentVolumeClaim instead: "+
				"under reclaimPolicy Delete that runs the ordinary teardown and removes this "+
				"object for you, and under Retain the PV becomes Released, which this guard "+
				"allows -- so retry the delete then",
			volume.Name, pv.Name)
	case pv.Status.Phase == corev1.VolumeAvailable:
		return nil, fmt.Errorf(
			"refusing to delete LocalVolume %q: PersistentVolume %q is Available, and deleting "+
				"this object destroys the data it describes. Its claimRef has already been cleared "+
				"for rebinding -- delete the PersistentVolume directly if you mean to discard it",
			volume.Name, pv.Name)
	case pv.Status.Phase == corev1.VolumePending && pv.Spec.ClaimRef != nil && pv.DeletionTimestamp == nil:
		return nil, fmt.Errorf(
			"refusing to delete LocalVolume %q: PersistentVolume %q is Pending but already carries a "+
				"claimRef, so it is on its way to Bound, and deleting this object destroys the data "+
				"it describes. Delete the PersistentVolumeClaim instead, or wait for the PV to bind "+
				"and retry",
			volume.Name, pv.Name)
	}
	return nil, nil
}
