// SPDX-License-Identifier: Apache-2.0

// Package legacygc is the controller half of legacy PersistentVolume
// cleanup: it watches for PVs stranded by
// rancher/local-path-provisioner, asks internal/policy/legacygc whether
// one qualifies, and drives it through a marked LocalVolume so the node
// agent's existing release path deletes it. It also exposes the
// uncollected-PV Prometheus metric.
package legacygc

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	policy "github.com/uubk/local-volume-csi/internal/policy/legacygc"
)

// DefaultResyncPeriod is how often a RECOVERABLE refusal is retried when
// ResyncPeriod is left at zero. Mirrors internal/controller/adoption's constant and
// resyncPeriod() pattern.
const DefaultResyncPeriod = 60 * time.Second

// finalizerNodeCleanup is agent.FinalizerNodeCleanup, restated rather
// than imported: this package runs in the CONTROLLER binary, which must
// never link the agent's filesystem and quota seams.
// finalizer_test.go pins the two together through a test-only import.
const finalizerNodeCleanup = "localvolume.k8s.maxf.dev/node-cleanup"

// Reconciler creates a marked LocalVolume for a stranded legacy PersistentVolume and
// deletes it, which runs the node agent's existing release path; once that record
// reports its teardown complete this deletes the PV and then removes the record's
// finalizer, in that order.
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

// recoverable reports whether a refusal can clear without anyone touching this
// PersistentVolume again, which decides whether to set a RequeueAfter.
func recoverable(refusal policy.Refusal) bool {
	switch refusal {
	case policy.RefusalAdopted,
		policy.RefusalPolicyRetain,
		policy.RefusalPathCollision,
		policy.Refusal(adoption.RefusalNoPoolsOnNode),
		policy.Refusal(adoption.RefusalPoolNotServing),
		policy.Refusal(adoption.RefusalNodeIdentityUnresolved):
		return true
	default:
		return false
	}
}

func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	// Uncached: a decision against a stale informer would act on a PV that has since
	// changed, and here the decision deletes data. A missing PV no longer returns at
	// once — a released record whose PV is already gone still needs its finalizer
	// removed, and the LocalVolume watch enqueues it under the PV's name.
	var pv corev1.PersistentVolume
	pvPresent := true
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &pv); {
	case apierrors.IsNotFound(err):
		pvPresent = false
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading PersistentVolume %s: %w", req.Name, err)
	}

	// The LocalVolume named after the PV; the two share a name by invariant, which is
	// what makes this single Get sufficient.
	var existing v1alpha1.LocalVolume
	existingPtr := &existing
	switch err := r.APIReader.Get(ctx, client.ObjectKey{Name: req.Name}, &existing); {
	case apierrors.IsNotFound(err):
		existingPtr = nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolume %s: %w", req.Name, err)
	}

	if !pvPresent {
		if policy.Released(existingPtr) {
			return r.finishRecord(ctx, existingPtr)
		}
		return reconcile.Result{}, nil
	}

	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing Nodes: %w", err)
	}
	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumePools: %w", err)
	}
	var nodeStatusList v1alpha1.LocalVolumeNodeList
	if err := r.Client.List(ctx, &nodeStatusList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumeNodes: %w", err)
	}
	statusByNode := make(map[string]*v1alpha1.LocalVolumeNode, len(nodeStatusList.Items))
	for i := range nodeStatusList.Items {
		statusByNode[nodeStatusList.Items[i].Name] = &nodeStatusList.Items[i]
	}

	// The interlock inputs. Both cache-served: the cluster-wide
	// PV informer is already paid for by the adoption reconciler, and
	// cmd/controller/main.go caches every LocalVolume in the cluster.
	var otherPVs corev1.PersistentVolumeList
	if err := r.Client.List(ctx, &otherPVs); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing PersistentVolumes: %w", err)
	}
	var otherVolumes v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &otherVolumes); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumes: %w", err)
	}

	verdict := policy.Evaluate(&pv, existingPtr, nodes.Items, poolList.Items, statusByNode,
		otherPVs.Items, otherVolumes.Items)

	switch verdict.Disposition {
	case policy.DispositionIgnore:
		return reconcile.Result{}, nil

	case policy.DispositionRefuse:
		if policy.Notify(verdict.Refusal) {
			r.Recorder.Event(&pv, corev1.EventTypeWarning, string(verdict.Refusal), verdict.Message)
		}
		if recoverable(verdict.Refusal) {
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}
		return reconcile.Result{}, nil

	case policy.DispositionClean:
		// Handled below, as its own statement rather than inline in this
		// case, so this switch's shape stays a plain three-way dispatch
		// with an explicit default -- see that default's comment for why.

	case policy.DispositionFinish:
		// The record is PRESENT and released. PV first — preconditioned on the UID
		// this pass read, IsNotFound swallowed for re-entrancy — then the finalizer.
		if policy.Ours(&pv) && policy.Collecting(&pv) {
			if err := r.Client.Delete(ctx, &pv, client.Preconditions{UID: &pv.UID}); err != nil && !apierrors.IsNotFound(err) {
				return reconcile.Result{}, fmt.Errorf("deleting PersistentVolume %s: %w", pv.Name, err)
			}
		}
		return r.finishRecord(ctx, existingPtr)

	default:
		// Without this default, a new disposition that misses a case falls into the
		// create/delete path below: for a PV whose collection is already settled that
		// recreates a cleanup record, re-runs Teardown silently, requeues and never
		// finishes — an unbounded loop with no event, and every existing test stays green
		// because none exercises an unknown disposition.
		return reconcile.Result{}, fmt.Errorf(
			"legacygc: unhandled disposition %q for PersistentVolume %s", verdict.Disposition, pv.Name)
	}

	// DispositionClean. volume ends up naming whichever LocalVolume this reconcile is
	// about to delete — the one just created, or the pre-existing marked record found
	// by the interlock Get — so its UID is available for the Delete precondition.
	volume := existingPtr
	if volume == nil {
		// The collision re-check, uncached, immediately before the one Create that
		// commits this PV to collection. The Lists that fed Evaluate are cache-served
		// and can be stale, and the hazard sequence IS a fresh write an informer has not
		// caught up with: a PVC recreated and a new PV provisioned at the same path.
		var freshPVs corev1.PersistentVolumeList
		if err := r.APIReader.List(ctx, &freshPVs); err != nil {
			return reconcile.Result{}, fmt.Errorf("re-listing PersistentVolumes: %w", err)
		}
		var freshVolumes v1alpha1.LocalVolumeList
		if err := r.APIReader.List(ctx, &freshVolumes); err != nil {
			return reconcile.Result{}, fmt.Errorf("re-listing LocalVolumes: %w", err)
		}
		if message := policy.CollidesAt(
			verdict.NodeName, verdict.Path, pv.Name,
			freshPVs.Items, freshVolumes.Items, nodes.Items, poolList.Items,
		); message != "" {
			if policy.Notify(policy.RefusalPathCollision) {
				r.Recorder.Event(&pv, corev1.EventTypeWarning, string(policy.RefusalPathCollision), message)
			}
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}

		cleanupRecord := &v1alpha1.LocalVolume{
			// The shared name lets the next reconcile find the cleanup record.
			ObjectMeta: metav1.ObjectMeta{
				Name: pv.Name,

				// THE FINALIZER IS SET AT CREATION, because the delete below follows
				// immediately: without one already on the object the apiserver removes
				// it before any node agent observes it, release() returns early, and the
				// directory is never touched while the PV is left annotated with no
				// record. Letting the agent add it is a race this ordering removes
				// entirely rather than narrows.
				Finalizers: []string{finalizerNodeCleanup},
			},
			Spec: v1alpha1.LocalVolumeSpec{
				NodeID:   verdict.NodeID,
				PoolName: verdict.Pool.Name,

				// Verbatim from the PV, never reconstructed: upstream's
				// directory is <pv>_<ns>_<pvc> by default and its
				// pathPattern is configurable besides.
				Path: verdict.Path,

				// The marker. Everything else on this object is
				// inert BECAUSE of it.
				LegacyCleanup: true,

				// Defence in depth: if the agent's legacyCleanup branch were bypassed,
				// these two decide what happens instead. Account applies no real limit
				// and Native means it does not walk and stamp the tree, so the worst case
				// is a chmod rather than enforcement against live legacy data.
				QuotaMode:  v1alpha1.QuotaModeAccount,
				Provenance: v1alpha1.ProvenanceNative,

				// requestedBytes carries a minimum of 1, so a PV with no capacity would
				// fail this Create's validation and hot-loop with no event. Capacity is
				// required on a PersistentVolume, so it should never be zero. Nothing
				// reads the value on a record that is never provisioned.
				RequestedBytes:    pv.Spec.Capacity.Storage().Value(),
				OvercommitPercent: 100,
			},
		}
		switch err := r.Client.Create(ctx, cleanupRecord); {
		case apierrors.IsAlreadyExists(err):
			// Our own uncached interlock Get found nothing by this name, and yet Create
			// says the name is taken — so a DIFFERENT writer created one in between,
			// the same-instant race the uncached read narrows but cannot close. Falling
			// through to the Delete would destroy whatever that writer just created,
			// most plausibly adoption's record for a tenant's migrated data.
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		case err != nil:
			return reconcile.Result{}, fmt.Errorf("creating cleanup record %s: %w", pv.Name, err)
		}
		r.Recorder.Event(&pv, corev1.EventTypeNormal, "LegacyCollecting", verdict.Message)
		volume = cleanupRecord
	}

	// Annotated only once the record EXISTS — created by this pass, or resumed onto
	// through Evaluate's marked-record short-circuit. Both routes reach here, which is
	// why this is not inside the create block: a crash between Create and this Update
	// leaves an unannotated PV with a record, and the next pass must finish the job.
	if !policy.Collecting(&pv) {
		if pv.Annotations == nil {
			pv.Annotations = map[string]string{}
		}
		pv.Annotations[policy.AnnotationCollectingAt] = time.Now().UTC().Format(time.RFC3339)
		if err := r.Client.Update(ctx, &pv); err != nil {
			return reconcile.Result{}, fmt.Errorf(
				"annotating PersistentVolume %s as collecting: %w", pv.Name, err)
		}
	}

	// Preconditioned on the UID of the object this reconcile actually read or created.
	// Deleting by name alone deletes WHATEVER object holds that name, and the interlock
	// Get and this Delete are not one atomic operation. A UID mismatch fails as a
	// Conflict, which surfaces as an error and a requeue rather than silent data loss.
	if err := r.Client.Delete(ctx, &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pv.Name},
	}, client.Preconditions{UID: &volume.UID}); err != nil && !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("deleting cleanup record %s: %w", pv.Name, err)
	}

	// The node agent's release is asynchronous and can block in
	// releaseFault on a pool that is temporarily unusable, so this
	// requeues rather than waiting inside the call.
	return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
}

// finishRecord removes a released cleanup record's node-cleanup finalizer, the last
// step of completion. The Update carries the resourceVersion of this pass's uncached
// read, so a concurrent writer makes it fail with a Conflict and the pass retries.
func (r *Reconciler) finishRecord(ctx context.Context, rec *v1alpha1.LocalVolume) (reconcile.Result, error) {
	if rec == nil || !controllerutil.ContainsFinalizer(rec, finalizerNodeCleanup) {
		return reconcile.Result{}, nil
	}
	controllerutil.RemoveFinalizer(rec, finalizerNodeCleanup)
	if err := r.Client.Update(ctx, rec); err != nil {
		return reconcile.Result{}, fmt.Errorf("removing the node-cleanup finalizer from cleanup record %s: %w", rec.Name, err)
	}
	return reconcile.Result{}, nil
}

// SetupWithManager registers the reconciler, predicated on upstream's provisioned-by
// annotation.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("legacygc").
		For(&corev1.PersistentVolume{}, builder.WithPredicates(predicate.NewPredicateFuncs(
			func(obj client.Object) bool {
				pv, ok := obj.(*corev1.PersistentVolume)
				return ok && pv.GetAnnotations()[policy.AnnotationProvisionedBy] == policy.ProvisionerLocalPath
			},
		))).
		// The node's releasedAt write reaches this reconciler without waiting on its 60s
		// resync. Mapped by name — the two objects share one — and predicated on
		// spec.legacyCleanup so ordinary volumes do not enqueue PV reconciles.
		Watches(&v1alpha1.LocalVolume{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: obj.GetName()}}}
			},
		), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			lv, ok := obj.(*v1alpha1.LocalVolume)
			return ok && lv.Spec.LegacyCleanup
		}))).
		Complete(r)
}
