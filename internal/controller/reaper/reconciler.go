// SPDX-License-Identifier: Apache-2.0

// Package reaper is the controller half of orphan handling: it watches
// LocalVolumes against the Node objects that back them, asks
// internal/policy/reaper for the verdict, and applies it -- marking or
// clearing Orphaned, removing the node-cleanup finalizer once
// orphanGracePeriod has passed under orphanPolicy Delete, and emitting
// the event series.
package reaper

import (
	"context"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
	policy "github.com/uubk/local-volume-csi/internal/policy/reaper"
)

const (
	// EventOrphaned is the Warning on the LocalVolume when it is first
	// marked. Warning, unlike internal/controller/retained's Normal: a vanished node
	// is a fault an operator must see.
	EventOrphaned = "Orphaned"
	// EventNodeReturned is the Normal event when the mark clears.
	EventNodeReturned = "NodeReturned"
	// EventOrphanReleased is the Warning when the reaper gives the data
	// up under orphanPolicy Delete: the finalizer removed, or a cleanup
	// record's releasedAt written for GC to finish.
	EventOrphanReleased = "OrphanReleased"
)

// Reconciler applies Evaluate's verdict.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder

	// Now is the clock the grace is measured against. Nil means
	// time.Now; envtest fixes it to move past a grace without sleeping
	// through one.
	Now func() time.Time
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile reads the volume uncached, resolves its identity against
// the CACHED Node list (a decision repeated every pass and reversible),
// applies the verdict, and -- before the one irreversible step --
// re-reads Nodes UNCACHED.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("volume", req.Name)

	var volume v1alpha1.LocalVolume
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &volume); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolume %s: %w", req.Name, err)
	}

	var pool v1alpha1.LocalVolumePool
	var poolPtr *v1alpha1.LocalVolumePool
	switch err := r.Client.Get(ctx, client.ObjectKey{Name: volume.Spec.PoolName}, &pool); {
	case apierrors.IsNotFound(err):
		poolPtr = nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolumePool %s: %w", volume.Spec.PoolName, err)
	default:
		poolPtr = &pool
	}

	matching, err := r.matchingNodes(ctx, r.Client, poolPtr, volume.Spec.NodeID)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("listing Nodes: %w", err)
	}

	verdict := policy.Evaluate(&volume, poolPtr, matching, r.now())

	switch verdict.Action {
	case policy.ActionStandDown:
		logger.V(1).Info(verdict.Message, "action", verdict.Action)

	case policy.ActionHold:
		logger.V(2).Info(verdict.Message, "action", verdict.Action)

	case policy.ActionMark:
		original := volume.DeepCopy()
		if volume.Status.OrphanedAt == nil {
			at := metav1.NewTime(r.now())
			volume.Status.OrphanedAt = &at
		}
		volume.Status.Phase = v1alpha1.VolumePhaseOrphaned
		meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
			Type: policy.ConditionReady, Status: metav1.ConditionFalse, Reason: policy.ReasonOrphaned,
			Message: verdict.Message, ObservedGeneration: volume.Generation,
		})
		if err := r.Client.Status().Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
			return reconcile.Result{}, fmt.Errorf("marking LocalVolume %s orphaned: %w", volume.Name, err)
		}
		if verdict.Transition {
			r.Recorder.Event(&volume, corev1.EventTypeWarning, EventOrphaned, verdict.Message)
			logger.Info("marked orphaned", "nodeID", volume.Spec.NodeID, "pool", volume.Spec.PoolName)
		} else {
			logger.Info("re-asserted the orphan mark over an agent's stale write")
		}

	case policy.ActionClear:
		// The phase is NEVER touched
		// here. A clear that wrote Pending would, on a node recreated
		// clean, land before the agent's first pass and hand it a Pending
		// native volume with no directory -- the one shape
		// internal/node/agent/provision.go's
		// data-missing guard must let through -- so the wipe would be
		// papered over.
		original := volume.DeepCopy()
		volume.Status.OrphanedAt = nil
		if volume.Status.Phase == v1alpha1.VolumePhaseOrphaned {
			meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
				Type: policy.ConditionReady, Status: metav1.ConditionFalse, Reason: policy.ReasonPending,
				Message: verdict.Message, ObservedGeneration: volume.Generation,
			})
		}
		if err := r.Client.Status().Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
			return reconcile.Result{}, fmt.Errorf("clearing the orphan mark on LocalVolume %s: %w", volume.Name, err)
		}
		r.Recorder.Event(&volume, corev1.EventTypeNormal, EventNodeReturned, verdict.Message)
		logger.Info("cleared the orphan mark; the node agent re-derives the phase")

	case policy.ActionRelease:
		// Decide on the cache, act on a fresh read -- through
		// the same predicate, so the two reads cannot disagree on which
		// Nodes they were looking at.
		n, err := r.matchingNodes(ctx, r.APIReader, poolPtr, volume.Spec.NodeID)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("re-listing Nodes before releasing %s: %w", volume.Name, err)
		}
		if n > 0 {
			logger.Info("release aborted: a fresh read finds the identity on a Node; the Node watch will clear the mark", "nodes", n)
			return reconcile.Result{}, nil
		}
		if volume.Spec.LegacyCleanup {
			// The signal, never the finalizer -- GC finishes.
			original := volume.DeepCopy()
			at := metav1.NewTime(r.now())
			volume.Status.ReleasedAt = &at
			meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
				Type: policy.ConditionReady, Status: metav1.ConditionFalse, Reason: policy.ReasonOrphaned,
				Message: verdict.Message, ObservedGeneration: volume.Generation,
			})
			if err := r.Client.Status().Patch(ctx, &volume, client.MergeFrom(original)); err != nil {
				return reconcile.Result{}, fmt.Errorf("writing releasedAt on cleanup record %s: %w", volume.Name, err)
			}
		} else {
			controllerutil.RemoveFinalizer(&volume, policy.FinalizerNodeCleanup)
			if err := r.Client.Update(ctx, &volume); err != nil {
				return reconcile.Result{}, fmt.Errorf("removing the node-cleanup finalizer from %s: %w", volume.Name, err)
			}
		}
		r.Recorder.Event(&volume, corev1.EventTypeWarning, EventOrphanReleased, verdict.Message)
		logger.Info("released", "legacyCleanup", volume.Spec.LegacyCleanup)

	default:
		return reconcile.Result{}, fmt.Errorf("LocalVolume %s: unhandled Action %q", volume.Name, verdict.Action)
	}

	return reconcile.Result{RequeueAfter: verdict.RequeueAfter}, nil
}

// matchingNodes reads the Nodes that carry nodeID under pool's identity
// key and counts them with MatchingNodes. read is the cache for the
// decision and the APIReader for the re-read, so both go through
// one predicate.
func (r *Reconciler) matchingNodes(
	ctx context.Context, read client.Reader, pool *v1alpha1.LocalVolumePool, nodeID string,
) (int, error) {
	if pool == nil || nodeID == "" {
		return 0, nil
	}
	var nodes corev1.NodeList
	if err := read.List(ctx, &nodes, client.MatchingLabels{pools.KeyFor(pool): nodeID}); err != nil {
		return 0, err
	}
	return policy.MatchingNodes(pool, nodeID, nodes.Items), nil
}

// SetupWithManager registers the three watches.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("reaper").
		For(&v1alpha1.LocalVolume{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.volumesForNode),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
				},
			})).
		Watches(&v1alpha1.LocalVolumePool{}, handler.EnqueueRequestsFromMapFunc(r.volumesForPool),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// volumesForNode maps a Node event to every cached LocalVolume whose
// (spec.poolName, spec.nodeID) the node's labels resolve to. On a
// delete event obj is the deleted Node with its labels; on an update
// controller-runtime calls this for BOTH the old and the new object
// (enqueue_mapped.go's Update, verified at v0.24.1), so a relabel
// reaches the volumes under both values.
func (r *Reconciler) volumesForNode(ctx context.Context, obj client.Object) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		log.FromContext(ctx).Error(err, "listing LocalVolumePools to map a Node event")
		return nil
	}
	identity := make(map[string]string, len(poolList.Items)) // pool name -> the value this node presents
	for i := range poolList.Items {
		if value, ok := node.Labels[pools.KeyFor(&poolList.Items[i])]; ok {
			identity[poolList.Items[i].Name] = value
		}
	}
	if len(identity) == 0 {
		return nil
	}
	var volumes v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		log.FromContext(ctx).Error(err, "listing LocalVolumes to map a Node event")
		return nil
	}
	var requests []reconcile.Request
	for i := range volumes.Items {
		lv := &volumes.Items[i]
		if value, ok := identity[lv.Spec.PoolName]; ok && value == lv.Spec.NodeID {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: lv.Name}})
		}
	}
	return requests
}

// volumesForPool maps a pool event to every cached LocalVolume naming it.
func (r *Reconciler) volumesForPool(ctx context.Context, obj client.Object) []reconcile.Request {
	var volumes v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		log.FromContext(ctx).Error(err, "listing LocalVolumes to map a LocalVolumePool event")
		return nil
	}
	var requests []reconcile.Request
	for i := range volumes.Items {
		if volumes.Items[i].Spec.PoolName == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: volumes.Items[i].Name}})
		}
	}
	return requests
}
