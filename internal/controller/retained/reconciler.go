// SPDX-License-Identifier: Apache-2.0

// Package retained is the controller half of reclamation: it watches
// LocalVolumes against their PersistentVolumes, asks
// internal/policy/retained for the verdict, and applies it -- marking or
// clearing retained, keeping spec.claim in step with the bound claim,
// and emitting the Retained/Rebound events.
package retained

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/retained"
)

const (
	// EventRetained is the Normal event on the LocalVolume when it is
	// marked. Normal, not Warning: a retained volume is the outcome the
	// operator chose by setting Retain.
	EventRetained = "Retained"
	// EventRebound is the Normal event when the mark clears -- the PV
	// left Released, whether to Available (claimRef cleared) or Bound.
	EventRebound = "Rebound"
)

// Reconciler applies Evaluate's verdict.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder
}

// Reconcile reads the volume named by req and the PersistentVolume of the
// same name (the shared-name invariant makes that one Get sufficient), then
// applies Evaluate. Every read is UNCACHED: the mark is durable, and a
// decision against a stale informer acts on a PV that has since moved.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("volume", req.Name)

	var volume v1alpha1.LocalVolume
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &volume); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolume %s: %w", req.Name, err)
	}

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

	verdict := policy.Evaluate(&volume, pvPtr)

	switch verdict.Action {
	case policy.ActionStandDown, policy.ActionHold:
		logger.V(2).Info(verdict.Message, "action", verdict.Action)

	case policy.ActionMark:
		original := volume.DeepCopy()
		at := retainedAtFor(pvPtr)
		volume.Status.RetainedAt = &at
		volume.Status.FormerClaim = verdict.FormerClaim
		if err := r.Client.Status().Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
			return reconcile.Result{}, fmt.Errorf("marking LocalVolume %s retained: %w", volume.Name, err)
		}
		r.Recorder.Event(&volume, corev1.EventTypeNormal, EventRetained, verdict.Message)
		logger.Info("marked retained", "formerClaim", verdict.FormerClaim)

	case policy.ActionClear:
		original := volume.DeepCopy()
		volume.Status.RetainedAt = nil
		volume.Status.FormerClaim = nil
		if err := r.Client.Status().Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
			return reconcile.Result{}, fmt.Errorf("clearing the retained mark on LocalVolume %s: %w", volume.Name, err)
		}
		r.Recorder.Event(&volume, corev1.EventTypeNormal, EventRebound, verdict.Message)
		logger.Info("cleared the retained mark")

	default:
		// A new policy Action added without a branch here fails
		// loudly rather than being silently ignored -- the same argument
		// internal/controller/legacygc makes for its Disposition switch.
		return reconcile.Result{}, fmt.Errorf("LocalVolume %s: unhandled Action %q", volume.Name, verdict.Action)
	}

	// AFTER the status write, so a crash between the two leaves
	// a Ready volume with a stale spec.claim that the next pass refreshes,
	// rather than a refreshed claim on a volume still reading Retained.
	// A separate patch because spec and status are separate subresources.
	if verdict.Action != policy.ActionStandDown && verdict.Claim != nil {
		original := volume.DeepCopy()
		volume.Spec.Claim = verdict.Claim
		if err := r.Client.Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
			return reconcile.Result{}, fmt.Errorf("refreshing spec.claim on LocalVolume %s: %w", volume.Name, err)
		}
		logger.Info("spec.claim refreshed", "claim", verdict.Claim)
	}

	return reconcile.Result{}, nil
}

// retainedAtFor is the instant the mark records: the PV's OWN
// lastPhaseTransitionTime when the apiserver kept one, else the
// controller's observation time.
func retainedAtFor(pv *corev1.PersistentVolume) metav1.Time {
	if pv != nil && pv.Status.LastPhaseTransitionTime != nil {
		return *pv.Status.LastPhaseTransitionTime
	}
	return metav1.Now()
}

// SetupWithManager registers the controller.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("retained").
		For(&v1alpha1.LocalVolume{}).
		Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: obj.GetName()}}}
			},
		)).
		Complete(r)
}
