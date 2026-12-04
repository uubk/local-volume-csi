// SPDX-License-Identifier: Apache-2.0

// Package swap is the controller half of the Tier 3 swap: it watches
// LocalVolumes and their legacy PersistentVolumes, asks
// internal/policy/swap for the next step, and drives the sequence that
// replaces the legacy hostPath/local PV and its PVC with CSI
// equivalents, without moving any data. It owns the controller-runtime
// wiring and the swap Prometheus metrics.
package swap

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/swap"
)

// DefaultResyncPeriod is how often a policy.StepWait or a missing-StorageClass pass is
// retried when ResyncPeriod is left at zero.
const DefaultResyncPeriod = 60 * time.Second

// Reconciler drives the Tier 3 swap sequence, keyed on LocalVolume and watching
// PersistentVolume. A Step this file's switch does not recognize falls through
// to an explicit error rather than silently dropping a mid-swap volume.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder

	ResyncPeriod time.Duration
}

func (r *Reconciler) resyncPeriod() time.Duration {
	if r.ResyncPeriod > 0 {
		return r.ResyncPeriod
	}
	return DefaultResyncPeriod
}

// recoverable reports whether a refusal can clear without anything touching an
// object SetupWithManager watches, which decides whether the policy.StepRefuse branch
// must set a RequeueAfter or may simply stop.
func recoverable(refusal policy.Refusal) bool {
	switch refusal {
	case policy.RefusalClaimInUse:
		return true
	case policy.RefusalForeignClaim:
		// Same test as policy.RefusalClaimInUse, same answer: the remedy is deleting a
		// PersistentVolumeClaim, which is not watched. Only where that claim is bound
		// to the replacement PV does deleting it touch a watched object at all, and
		// then only under Retain.
		return true
	default:
		return false
	}
}

// Reconcile reads the volume named by req, the PersistentVolume of the same name,
// the claim policy.ClaimName resolves (or none), and the pods in that claim's namespace,
// then applies policy.Evaluate's verdict.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var volume v1alpha1.LocalVolume
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &volume); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolume %s: %w", req.Name, err)
	}

	// LocalVolume.Name == PersistentVolume.Name is an invariant, which is what makes
	// this single Get sufficient rather than a ClaimRef-style lookup.
	var pv corev1.PersistentVolume
	var pvPtr *corev1.PersistentVolume
	switch err := r.APIReader.Get(ctx, client.ObjectKey{Name: volume.Name}, &pv); {
	case apierrors.IsNotFound(err):
		pvPtr = nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading PersistentVolume %s: %w", volume.Name, err)
	default:
		pvPtr = &pv
	}

	// policy.ClaimName resolves spec.swap.Claim over spec.claim whenever the former is
	// present; see its doc for the rule this reconciler must not re-implement.
	var claim corev1.PersistentVolumeClaim
	var claimPtr *corev1.PersistentVolumeClaim
	var pods corev1.PodList
	if namespace, name, ok := policy.ClaimName(&volume); ok {
		switch err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &claim); {
		case apierrors.IsNotFound(err):
			claimPtr = nil
		case err != nil:
			return reconcile.Result{}, fmt.Errorf("reading PersistentVolumeClaim %s/%s: %w", namespace, name, err)
		default:
			claimPtr = &claim
		}
		// policy.Evaluate's pod gate is the only consumer of pods and is reachable only once
		// a swap is requested. Gating on that same condition — rather than on
		// claimPtr != nil, true for any untouched adopted volume — keeps this
		// uncached, namespace-wide List off every pass of every eligible volume.
		if claimPtr != nil && (volume.Spec.Swap != nil || policy.Triggered(pvPtr)) {
			if err := r.APIReader.List(ctx, &pods, client.InNamespace(namespace)); err != nil {
				return reconcile.Result{}, fmt.Errorf("listing Pods in %s: %w", namespace, err)
			}
		}
	}

	verdict := policy.Evaluate(&volume, pvPtr, claimPtr, pods.Items)

	switch verdict.Step {
	case policy.StepIgnore:
		// Silent by design; see policy.StepIgnore's own doc.
		return reconcile.Result{}, nil

	case policy.StepRefuse:
		// Refusals at row 0 event on the PV, and row 0 requires policy.Triggered(pv), so
		// pvPtr is non-nil there. A mid-flight refusal has no such guarantee — claim
		// non-nil with pv nil is a real state — so it events on the volume instead.
		target := client.Object(&volume)
		if volume.Spec.Swap == nil && pvPtr != nil {
			target = pvPtr
		}
		// verdict.Message carries only a count, because policy.Evaluate has no cluster to
		// name pods against. Naming which pods to scale down is what makes this
		// refusal actionable, and this is the one place that decides message text.
		message := verdict.Message
		if len(verdict.Pods) > 0 {
			message = fmt.Sprintf("%s: %s", verdict.Message, strings.Join(verdict.Pods, ", "))
		}
		r.Recorder.Event(target, corev1.EventTypeWarning, string(verdict.Refusal), message)
		// See recoverable() above for what a live cluster measured when this branch
		// returned an empty Result for every refusal.
		if recoverable(verdict.Refusal) {
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}
		return reconcile.Result{}, nil

	case policy.StepWait:
		// policy.StepWait is not a refusal, so policy.Verdict carries no Refusal and a branch that
		// only events on one would emit nothing. Neither watched object changes while
		// this waits on a PersistentVolumeClaim, so without a timer a wait whose cause
		// never resolves sits invisible until the ten-hour default resync.
		r.Recorder.Event(&volume, corev1.EventTypeNormal, "SwapWaiting", verdict.Message)
		return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil

	case policy.StepCapture:
		return r.capture(ctx, &volume, pvPtr, claimPtr)

	case policy.StepDeleteClaim:
		// policy.Evaluate reaches this step only from its claim != nil branch, so claimPtr
		// is guaranteed non-nil here.
		return r.deleteClaim(ctx, &volume, claimPtr)

	case policy.StepDeleteVolume:
		// policy.Evaluate reaches this step only from its claim == nil, pv != nil
		// fallthrough, so pvPtr is non-nil; reaching it also requires swap != nil, so
		// volume.Spec.Swap is safe to dereference in deleteVolume.
		return r.deleteVolume(ctx, &volume, pvPtr)

	case policy.StepCreateReplacement:
		return r.createReplacement(ctx, &volume)

	case policy.StepRecreateClaim:
		return r.recreateClaim(ctx, &volume)

	case policy.StepComplete:
		// policy.Evaluate's gate is the only place policy.StepComplete is returned, so both
		// claimPtr and pvPtr are guaranteed non-nil here.
		return r.complete(ctx, &volume, pvPtr, claimPtr)

	default:
		// Every Step this switch does not name falls through with an explicit error
		// rather than a silent no-op, so a missing branch fails loudly instead of
		// dropping a mid-swap volume on the floor.
		return reconcile.Result{}, fmt.Errorf(
			"swap: LocalVolume %s: step %q has no executor in this build", volume.Name, verdict.Step)
	}
}

// capture applies and verifies Retain, then writes the snapshot that makes the
// rest of the sequence recoverable after a crash.
func (r *Reconciler) capture(
	ctx context.Context, volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume, claim *corev1.PersistentVolumeClaim,
) (reconcile.Result, error) {
	// policy.Evaluate's row-0 branch never examines claim, so an Adopted volume with no
	// claim — the legacy PV had no claimRef, or the named claim has since been
	// deleted — reaches here ordinarily. There is nothing to snapshot, and
	// ClaimSnapshot's MinLength=1 fields mean one cannot even be constructed.
	if claim == nil {
		r.Recorder.Event(pv, corev1.EventTypeWarning, string(policy.RefusalSwapNoClaim), fmt.Sprintf(
			"swap requested for LocalVolume %s but it names no PersistentVolumeClaim to "+
				"capture, or the one it names does not exist; nothing to capture until it does",
			volume.Name))
		return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
	}

	// Captured BEFORE the Retain patch: when the claim names no StorageClass there
	// is no provisioning target for the replacement to imitate, so the reclaim
	// policy falls back to whatever this PV carried. Reading it after the patch
	// would observe the Retain this function puts there for an unrelated reason.
	originalReclaimPolicy := pv.Spec.PersistentVolumeReclaimPolicy

	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
		if err := r.Client.Update(ctx, pv); err != nil {
			return reconcile.Result{}, fmt.Errorf(
				"patching PersistentVolume %s to reclaimPolicy Retain: %w", pv.Name, err)
		}
	}

	// Re-read uncached rather than trust the Update return value, so a patch that
	// silently did not land is caught before spec.swap is written. Runs
	// unconditionally even when Retain was already set: this reconciler is
	// re-entrant, and the object this pass verifies must be the one it just read.
	var verify corev1.PersistentVolume
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: pv.Name}, &verify); err != nil {
		return reconcile.Result{}, fmt.Errorf(
			"re-reading PersistentVolume %s to verify Retain landed: %w", pv.Name, err)
	}
	if verify.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		return reconcile.Result{}, fmt.Errorf(
			"PersistentVolume %s reports reclaimPolicy %q after patching to Retain; refusing "+
				"to write spec.swap until Retain is observed",
			pv.Name, verify.Spec.PersistentVolumeReclaimPolicy)
	}

	// A second decision site, deliberately: policy.Evaluate's signature carries no
	// StorageClass list, so policy.RefusalNoStorageClass is declared there but produced
	// only here. It duplicates no decision logic — policy.Evaluate has already committed to
	// policy.StepCapture — it only resolves a value policy.Evaluate has no input for.
	className := policy.ClaimClassName(claim)
	reclaimPolicy := originalReclaimPolicy
	if className != "" {
		var sc storagev1.StorageClass
		switch err := r.APIReader.Get(ctx, client.ObjectKey{Name: className}, &sc); {
		case apierrors.IsNotFound(err):
			// A row-0 refusal, so the event goes on the PV.
			r.Recorder.Event(pv, corev1.EventTypeWarning, string(policy.RefusalNoStorageClass),
				fmt.Sprintf("captured claim %s/%s names StorageClass %q, which does not exist; "+
					"the replacement PV's reclaim policy cannot be resolved",
					claim.Namespace, claim.Name, className))
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		case err != nil:
			return reconcile.Result{}, fmt.Errorf("reading StorageClass %s: %w", className, err)
		default:
			// StorageClass carries ReclaimPolicy directly, not under.Spec — it has no
			// spec/status split. A nil pointer is the apiserver's default of Delete.
			reclaimPolicy = corev1.PersistentVolumeReclaimDelete
			if sc.ReclaimPolicy != nil {
				reclaimPolicy = *sc.ReclaimPolicy
			}
		}
	}

	// Spec is deep-copied so clearing the SwapSpec on completion cannot alias the
	// PersistentVolumeClaimSpec this function read from the apiserver.
	volume.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt:   metav1.Now(),
		FormerPVUID:   string(pv.UID),
		ReclaimPolicy: string(reclaimPolicy),
		Claim: &v1alpha1.ClaimSnapshot{
			Namespace:   claim.Namespace,
			Name:        claim.Name,
			UID:         string(claim.UID),
			Labels:      claim.Labels,
			Annotations: claim.Annotations,
			Spec:        *claim.Spec.DeepCopy(),
		},
	}
	if err := r.Client.Update(ctx, volume); err != nil {
		return reconcile.Result{}, fmt.Errorf("writing spec.swap for LocalVolume %s: %w", volume.Name, err)
	}

	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapCaptured", fmt.Sprintf(
		"captured PersistentVolumeClaim %s/%s and PersistentVolume %s (uid %s) for the swap; "+
			"the replacement will carry reclaimPolicy %q",
		claim.Namespace, claim.Name, pv.Name, pv.UID, reclaimPolicy))

	return reconcile.Result{}, nil
}

// deleteClaim deletes the tenant's PVC once policy.Evaluate's pod gate has found nothing
// referencing it. It does not re-list pods: Reconcile's own List already fed
// policy.Evaluate the pods this verdict was decided against.
//
// The delete is preconditioned on the UID capture() wrote into spec.swap.claim.uid, so
// it can only ever take the captured claim, and on the resourceVersion the verdict was
// decided against, because that claim may have been unbound then and the binder can
// hand it another volume in between. Either mismatch is a Conflict, which returns as an
// error and has the next pass decide again.
func (r *Reconciler) deleteClaim(
	ctx context.Context, volume *v1alpha1.LocalVolume, claim *corev1.PersistentVolumeClaim,
) (reconcile.Result, error) {
	snapshot, err := capturedClaim(volume)
	if err != nil {
		return reconcile.Result{}, err
	}
	uid := types.UID(snapshot.UID)
	if err := r.Client.Delete(ctx, claim, client.Preconditions{
		UID: &uid, ResourceVersion: &claim.ResourceVersion,
	}); err != nil && !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf(
			"deleting PersistentVolumeClaim %s/%s (uid precondition %s): %w",
			claim.Namespace, claim.Name, uid, err)
	}
	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapClaimDeleted", fmt.Sprintf(
		"deleted PersistentVolumeClaim %s/%s", claim.Namespace, claim.Name))
	return reconcile.Result{}, nil
}

// deleteVolume deletes the legacy PersistentVolume, preconditioned on the UID
// capture() wrote into spec.swap.formerPVUID rather than on pv.UID as read by
// THIS pass.
func (r *Reconciler) deleteVolume(
	ctx context.Context, volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume,
) (reconcile.Result, error) {
	uid := types.UID(volume.Spec.Swap.FormerPVUID)
	if err := r.Client.Delete(ctx, pv, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf(
			"deleting PersistentVolume %s (uid precondition %s): %w", pv.Name, uid, err)
	}
	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapVolumeDeleted", fmt.Sprintf(
		"deleted PersistentVolume %s", pv.Name))
	return reconcile.Result{}, nil
}

// capturedClaim returns the snapshot this volume's remaining steps must be built
// from, or an error naming what is missing.
func capturedClaim(volume *v1alpha1.LocalVolume) (*v1alpha1.ClaimSnapshot, error) {
	if volume.Spec.Swap == nil {
		return nil, fmt.Errorf(
			"swap: LocalVolume %s: spec.swap is nil at a mid-swap step; the sequence cannot "+
				"continue without the snapshot the capture pass writes", volume.Name)
	}
	if volume.Spec.Swap.Claim == nil {
		return nil, fmt.Errorf(
			"swap: LocalVolume %s: spec.swap.claim is nil but spec.swap.completedAt is not "+
				"set; there is no captured claim to rebuild the replacement PV or the tenant's "+
				"PVC from, and this reconciler will not guess one", volume.Name)
	}
	return volume.Spec.Swap.Claim, nil
}

// createReplacement creates the CSI PersistentVolume with its claimRef pre-bound.
func (r *Reconciler) createReplacement(
	ctx context.Context, volume *v1alpha1.LocalVolume,
) (reconcile.Result, error) {
	if _, err := capturedClaim(volume); err != nil {
		return reconcile.Result{}, err
	}

	var pool v1alpha1.LocalVolumePool
	switch err := r.APIReader.Get(ctx, client.ObjectKey{Name: volume.Spec.PoolName}, &pool); {
	case apierrors.IsNotFound(err):
		// The event goes on the LocalVolume rather than the PV, because reaching this
		// step requires policy.Evaluate's pv == nil branch: there is no PersistentVolume
		// left to record anything against.
		r.Recorder.Event(volume, corev1.EventTypeWarning, string(policy.RefusalPoolMissing), fmt.Sprintf(
			"LocalVolume %s names LocalVolumePool %q, which does not exist; the replacement "+
				"PV's spec.nodeAffinity cannot be built without the pool's nodeIdentityKey, "+
				"and this reconciler will not guess it",
			volume.Name, volume.Spec.PoolName))
		return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolumePool %s: %w", volume.Spec.PoolName, err)
	}

	pv := policy.BuildReplacement(volume, &pool)

	// IsAlreadyExists is swallowed for the re-entrancy reason deleteClaim gives. It
	// does not mask a foreign object either: policy.Evaluate re-decides from observed state
	// on the next pass, and its legacySource check adjudicates whatever is there.
	if err := r.Client.Create(ctx, pv); err != nil && !apierrors.IsAlreadyExists(err) {
		return reconcile.Result{}, fmt.Errorf("creating replacement PersistentVolume %s: %w", pv.Name, err)
	}

	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapReplacementCreated", fmt.Sprintf(
		"created replacement CSI PersistentVolume %s, claimRef pre-bound to %s/%s with no UID, "+
			"reclaimPolicy %q",
		pv.Name, pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name,
		pv.Spec.PersistentVolumeReclaimPolicy))

	return reconcile.Result{}, nil
}

// recreateClaim replays the tenant's PersistentVolumeClaim from the snapshot.
// This is the step that makes the sequence a swap rather than a deletion:
// everything the tenant had was captured before anything destructive happened.
func (r *Reconciler) recreateClaim(
	ctx context.Context, volume *v1alpha1.LocalVolume,
) (reconcile.Result, error) {
	if _, err := capturedClaim(volume); err != nil {
		return reconcile.Result{}, err
	}

	claim := policy.BuildRecreatedClaim(volume)

	// IsAlreadyExists is swallowed for createReplacement's re-entrancy reason. What
	// it covers is narrow: a foreign claim appearing between policy.Evaluate's read and this
	// Create, which policy.Evaluate's policy.StepComplete gate adjudicates on the next pass.
	if err := r.Client.Create(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		return reconcile.Result{}, fmt.Errorf(
			"recreating PersistentVolumeClaim %s/%s: %w", claim.Namespace, claim.Name, err)
	}

	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapClaimRecreated", fmt.Sprintf(
		"recreated PersistentVolumeClaim %s/%s from the snapshot, naming volume %s",
		claim.Namespace, claim.Name, claim.Spec.VolumeName))

	return reconcile.Result{}, nil
}

// complete is the sequence's last row, reached only from policy.Evaluate's own gate, so
// pv and claim are both non-nil and claim is genuinely the replacement bound to
// the replacement PV.
func (r *Reconciler) complete(
	ctx context.Context, volume *v1alpha1.LocalVolume, pv *corev1.PersistentVolume, claim *corev1.PersistentVolumeClaim,
) (reconcile.Result, error) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[policy.AnnotationSwappedAt] = time.Now().UTC().Format(time.RFC3339)
	if err := r.Client.Update(ctx, pv); err != nil {
		return reconcile.Result{}, fmt.Errorf(
			"stamping %s on replacement PersistentVolume %s: %w", policy.AnnotationSwappedAt, pv.Name, err)
	}

	completed := metav1.Now()
	volume.Spec.Swap.CompletedAt = &completed
	volume.Spec.Swap.Claim = nil
	volume.Spec.Claim = &v1alpha1.ClaimRef{
		Namespace: claim.Namespace,
		Name:      claim.Name,
		UID:       string(claim.UID),
	}
	if err := r.Client.Update(ctx, volume); err != nil {
		return reconcile.Result{}, fmt.Errorf("completing swap for LocalVolume %s: %w", volume.Name, err)
	}

	r.Recorder.Event(volume, corev1.EventTypeNormal, "SwapCompleted", fmt.Sprintf(
		"swap complete: PersistentVolumeClaim %s/%s is bound to replacement PersistentVolume %s",
		claim.Namespace, claim.Name, pv.Name))

	return reconcile.Result{}, nil
}

// SetupWithManager registers the reconciler on LocalVolume, watching
// PersistentVolume mapped by name — free, because the two share a name by
// invariant and it is the same lookup Reconcile's own PV Get performs.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("swap").
		For(&v1alpha1.LocalVolume{}).
		Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: obj.GetName()}}}
			},
		)).
		Complete(r)
}
