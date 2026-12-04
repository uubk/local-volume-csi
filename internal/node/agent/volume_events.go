// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// volumeEvents filters the LocalVolume watch. Creations and deletions always
// pass; updates pass when volumeNeedsPass says so.
func volumeEvents() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, okBefore := e.ObjectOld.(*v1alpha1.LocalVolume)
			after, okAfter := e.ObjectNew.(*v1alpha1.LocalVolume)
			if !okBefore || !okAfter {
				return true
			}
			return volumeNeedsPass(before, after)
		},
	}
}

// volumeNeedsPass reports whether an update carries something this agent acts
// on that a pass of its own did not write.
//
// A pass writes the usage it has just read, so an agent woken by its own status
// write runs a pass per write for as long as the volume is in use. The status
// fields below are therefore the ones the agent reads and another writer sets,
// and nothing else in status counts. Usage is refreshed by the resync timer,
// and a pass that has more to do asks for the next one through RequeueAfter.
func volumeNeedsPass(before, after *v1alpha1.LocalVolume) bool {
	switch {
	// The informer replaying its cache, which backs up a missed event.
	case before.ResourceVersion == after.ResourceVersion:
		return true

	// Deleted and recreated under the same name between two lists.
	case before.UID != after.UID:
		return true

	// Every spec change, and a deletion request, which the apiserver counts
	// as a generation too.
	case before.Generation != after.Generation,
		before.DeletionTimestamp.IsZero() != after.DeletionTimestamp.IsZero():
		return true

	// On a live volume the finalizer has to go back on. On a deleted one that
	// another finalizer still holds, the projection drops the allocation.
	case controllerutil.ContainsFinalizer(before, FinalizerNodeCleanup) &&
		!controllerutil.ContainsFinalizer(after, FinalizerNodeCleanup):
		return true

	// The agent only ever removes the Force policy, once it is applied.
	case !enforcement.Forced(before.Labels) && enforcement.Forced(after.Labels):
		return true

	// The agent writes this label to agree with status, so one that changed
	// and disagrees was edited by somebody else.
	case exceedsLabel(before) != exceedsLabel(after) && exceedsLabelStale(after):
		return true

	// The controller's marks. retainedAt decides between Ready and Retained.
	// formerClaim only ever accompanies it, and nothing here reads it.
	case !before.Status.RetainedAt.Equal(after.Status.RetainedAt),
		!phaseLeftToAgent(before) && phaseLeftToAgent(after):
		return true

	// A Failed volume and a released cleanup record have no timer, so an edit
	// that takes them out of that state is the only notice there is. The
	// agent's own way out of Failed is Releasing.
	case before.Status.Phase == v1alpha1.VolumePhaseFailed &&
		after.Status.Phase != v1alpha1.VolumePhaseFailed &&
		after.Status.Phase != v1alpha1.VolumePhaseReleasing,
		before.Status.ReleasedAt != nil && after.Status.ReleasedAt == nil:
		return true
	}
	return false
}

// phaseLeftToAgent reports whether the controller has withdrawn its orphan mark
// and left the phase for this agent to derive again.
//
// While the mark stands there is nothing to do here. The controller then
// rewrites the phase whenever this agent overwrites it, so answering that write
// would have the two overrule each other without a pause.
func phaseLeftToAgent(volume *v1alpha1.LocalVolume) bool {
	return volume.Status.Phase == v1alpha1.VolumePhaseOrphaned && volume.Status.OrphanedAt == nil
}

func exceedsLabel(volume *v1alpha1.LocalVolume) string {
	return volume.Labels[LabelExceedsRequest]
}

// exceedsLabelStale reports whether the exceeds-request label disagrees with
// the status it mirrors.
func exceedsLabelStale(volume *v1alpha1.LocalVolume) bool {
	value, present := volume.Labels[LabelExceedsRequest]
	if volume.Status.ExceedsRequest {
		return value != exceedsRequestValue
	}
	return present
}

// ownNode reads this node's LocalVolumeNode from the cache. It is nil until
// NodeReconciler has created it.
func (r *VolumeReconciler) ownNode(ctx context.Context) (*v1alpha1.LocalVolumeNode, error) {
	var node v1alpha1.LocalVolumeNode
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.NodeName}, &node); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading LocalVolumeNode %q: %w", r.NodeName, err)
	}
	return &node, nil
}

// publishedElsewhere reports whether the identity this node last published
// rules the volume out. Every agent receives every LocalVolume, and this
// answers from the cache what would otherwise cost an API read per node.
//
// It only ever rules out. A volume it lets through still has its ownership
// decided by nodeContext, on an uncached Node. One it rules out because this
// node's identity has just changed is picked up by the LocalVolumeNode watch
// once the new identity is published, which is also when the duplicate scan's
// verdict on that identity is known.
func publishedElsewhere(volume *v1alpha1.LocalVolume, node *v1alpha1.LocalVolumeNode) bool {
	return node != nil && node.Status.NodeID != "" && node.Status.NodeID != volume.Spec.NodeID
}

// identityEvents passes an event on this node's own LocalVolumeNode that
// publishes an identity.
func (r *VolumeReconciler) identityEvents() predicate.Predicate {
	published := func(object client.Object) string {
		node, ok := object.(*v1alpha1.LocalVolumeNode)
		if !ok || node.Name != r.NodeName {
			return ""
		}
		return node.Status.NodeID
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return published(e.Object) != "" },
		UpdateFunc: func(e event.UpdateEvent) bool {
			id := published(e.ObjectNew)
			return id != "" && id != published(e.ObjectOld)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// volumesForIdentityOf maps this node's LocalVolumeNode to the volumes its
// published identity owns.
func (r *VolumeReconciler) volumesForIdentityOf(ctx context.Context, object client.Object) []reconcile.Request {
	node, ok := object.(*v1alpha1.LocalVolumeNode)
	if !ok || node.Status.NodeID == "" {
		return nil
	}
	var volumes v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		log.FromContext(ctx).Error(err, "listing the volumes of a newly published identity",
			"nodeID", node.Status.NodeID)
		return nil
	}
	owned := volumesForIdentity(volumes.Items, node.Status.NodeID)
	requests := make([]reconcile.Request, 0, len(owned))
	for i := range owned {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&owned[i])})
	}
	return requests
}
