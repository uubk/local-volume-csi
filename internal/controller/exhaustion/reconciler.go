// SPDX-License-Identifier: Apache-2.0

// Package exhaustion is the controller half of exhaustion handling: it
// reads each Node's measured pool usage, asks internal/policy/exhaustion
// for the verdict, and applies it -- writing the out-of-space taint with
// its hysteresis and dwell, the Cluster Autoscaler scale-down annotation, and
// emitting the event series and the top-consumers report. It owns the
// controller-runtime wiring; the node agent does the measuring.
package exhaustion

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/controller/csi"
	policy "github.com/uubk/local-volume-csi/internal/policy/exhaustion"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// Reconciler is the controller half,
// keyed on the NODE NAME. One pass reads the Node uncached
// (it is the object written), everything else from the cache, decides
// the taint, scale-down protection and every event, writes the Node once under an
// optimistic lock, and emits events only after that write landed.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder

	// NodeStatusMaxAge is how old LocalVolumeNode.status.observedAt may be
	// before the agent counts as silent, the same limit that stops volumes
	// from being placed on the node. Zero means csi.DefaultNodeStatusMaxAge.
	NodeStatusMaxAge time.Duration

	// Now is the clock the dwell and re-emit are measured against. Nil
	// means time.Now; envtest moves it past a dwell without sleeping.
	Now func() time.Time

	trackerOnce sync.Once
	tracker     *policy.Tracker

	// reconciled, when set, is called with the request name at the end
	// of every pass. Tests use it to prove a heartbeat does NOT reach
	// here; production leaves it nil.
	reconciled func(string)
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reconciler) nodeStatusMaxAge() time.Duration {
	if r.NodeStatusMaxAge > 0 {
		return r.NodeStatusMaxAge
	}
	return csi.DefaultNodeStatusMaxAge
}

func (r *Reconciler) track() *policy.Tracker {
	r.trackerOnce.Do(func() {
		if r.tracker == nil {
			r.tracker = policy.NewTracker()
		}
	})
	return r.tracker
}

func poolKey(node, pool, axis string) string { return "pool/" + node + "/" + pool + "/" + axis }
func volumeKey(uid, axis string) string      { return "volume/" + uid + "/" + axis }

// Reconcile is the pass.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("node", req.Name)
	if r.reconciled != nil {
		defer r.reconciled(req.Name)
	}

	// 1. The Node, UNCACHED: it is the object this pass may write, and
	// the optimistic lock needs the current resourceVersion, not the
	// cache's.
	var node corev1.Node
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &node); {
	case apierrors.IsNotFound(err):
		r.track().Forget("pool/" + req.Name + "/")
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading Node %s: %w", req.Name, err)
	}

	// 2. Pools and volumes, cached; the identity mapping.
	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumePools: %w", err)
	}
	var volumeList v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumeList); err != nil {
		return reconcile.Result{}, fmt.Errorf("listing LocalVolumes: %w", err)
	}
	poolsByName := make(map[string]*v1alpha1.LocalVolumePool, len(poolList.Items))
	for i := range poolList.Items {
		poolsByName[poolList.Items[i].Name] = &poolList.Items[i]
	}
	byPool := policy.VolumesOn(&node, poolList.Items, volumeList.Items)
	hostsVolumes := len(byPool) > 0

	// Without agent status there is no taint decision, but volumes still need scale-down protection.
	var lvn v1alpha1.LocalVolumeNode
	hasStatus := true
	switch err := r.Client.Get(ctx, req.NamespacedName, &lvn); {
	case apierrors.IsNotFound(err):
		hasStatus = false
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolumeNode %s: %w", req.Name, err)
	}

	// 4. Per-pool verdicts. Which pools select the node comes from the
	// API, their figures from the agent: the published list still names a
	// pool that has left until the agent writes again, and an agent that
	// left with the pool never does.
	now := r.now()
	var verdicts []policy.PoolVerdict
	statuses := map[string]v1alpha1.PoolStatus{}
	judged := map[string]bool{}
	if hasStatus {
		for _, status := range lvn.Status.Pools {
			statuses[status.Name] = status
		}
		for _, pool := range pools.Select(poolList.Items, node.Labels) {
			effective := policy.PolicyFor(&pool)
			verdict := policy.PoolVerdict{
				Name: pool.Name, Policy: effective.OutOfSpacePolicy,
				HighWater: effective.HighWaterPercent, LowWater: effective.LowWaterPercent,
				Dwell: time.Duration(effective.MinTaintDurationSeconds) * time.Second,
			}
			status, published := statuses[pool.Name]
			if fullness, ok := policy.PoolFullness(status); ok {
				verdict.Evaluated = true
				verdict.Fullness = fullness
				verdict.Percent, verdict.Axis = fullness.Max()
			}
			verdicts = append(verdicts, verdict)
			judged[pool.Name] = published
		}
	}
	// A pool that no longer selects the node, or that the agent does not
	// publish, takes its held levels with it. A FAULTED pool is still
	// published and keeps them.
	r.track().ForgetExcept("pool/"+node.Name+"/", judged)

	// The agent creates the object before it first writes the status, so
	// a zero observedAt is a silent agent, not one reporting no pools.
	agentReporting := hasStatus && now.Sub(lvn.Status.ObservedAt.Time) <= r.nodeStatusMaxAge()
	current := policy.OurTaint(&node)
	decision := policy.DesiredTaint(verdicts, agentReporting, current, now)

	// 5. The one write.
	changed, err := r.writeNode(ctx, &node, decision, hostsVolumes)
	if err != nil {
		return reconcile.Result{}, err
	}
	if changed {
		logger.Info("node updated", "taint", decision.Action, "hostsVolumes", hostsVolumes)
	}

	// 6. Events, after the write landed, so a Conflict never announces
	// a taint that did not land.
	reports := map[string]policy.Report{}
	reportFor := func(poolName string) policy.Report {
		if report, ok := reports[poolName]; ok {
			return report
		}
		report := r.report(ctx, &node, byPool[poolName])
		reports[poolName] = report
		return report
	}
	if changed {
		switch decision.Action {
		case policy.TaintApply, policy.TaintReplace:
			r.Recorder.Event(&node, corev1.EventTypeWarning, policy.EventOutOfSpaceTainted,
				taintAppliedMessage(node.Name, decision, reportFor(decision.Pool)))
		case policy.TaintRemove:
			r.Recorder.Event(&node, corev1.EventTypeNormal, policy.EventOutOfSpaceTaintRemoved,
				taintRemovedMessage(node.Name, decision, current))
		}
	}
	if hasStatus {
		r.emitPoolEvents(&node, &lvn, verdicts, statuses, poolsByName, reportFor, now)
		r.emitVolumeEvents(ctx, &node, byPool, poolsByName, now)
	}
	return reconcile.Result{}, nil
}

// writeNode rebuilds the Node's taints (every taint whose key is not
// ours kept in place, ours replaced, added or dropped per decision),
// the scale-down annotation and its ownership marker, and patches under
// an optimistic lock when anything differs. spec.taints has no
// patch-strategy tag, so a merge patch replaces the WHOLE list: without
// the lock this patch, built from a read moments ago, would race
// kubelet's and the node lifecycle controller's taint writes and could
// drop theirs.
func (r *Reconciler) writeNode(ctx context.Context, node *corev1.Node, decision policy.TaintDecision, hostsVolumes bool) (bool, error) {
	original := node.DeepCopy()

	var taints []corev1.Taint
	placed := false
	for _, taint := range node.Spec.Taints {
		if taint.Key != policy.TaintKey {
			taints = append(taints, taint)
			continue
		}
		if decision.Taint != nil && !placed {
			taints = append(taints, *decision.Taint)
			placed = true
		}
	}
	if decision.Taint != nil && !placed {
		taints = append(taints, *decision.Taint)
	}
	node.Spec.Taints = taints

	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	// The legacy marker owns only the label. It cannot establish ownership of
	// a pre-existing autoscaler annotation, even when their values match.
	const legacyLabelOwner = "localvolume.k8s.maxf.dev/scale-down-disabled-by"
	if node.Annotations[legacyLabelOwner] == policy.ScaleDownDisabledByValue {
		if node.Labels[policy.AnnotationScaleDownDisabled] == "true" {
			delete(node.Labels, policy.AnnotationScaleDownDisabled)
		}
		delete(node.Annotations, legacyLabelOwner)
	}
	ours := node.Annotations[policy.AnnotationScaleDownDisabledBy] == policy.ScaleDownDisabledByValue
	if hostsVolumes {
		if _, present := node.Annotations[policy.AnnotationScaleDownDisabled]; !present {
			node.Annotations[policy.AnnotationScaleDownDisabled] = "true"
			node.Annotations[policy.AnnotationScaleDownDisabledBy] = policy.ScaleDownDisabledByValue
		}
	} else if ours {
		if node.Annotations[policy.AnnotationScaleDownDisabled] == "true" {
			delete(node.Annotations, policy.AnnotationScaleDownDisabled)
		}
		delete(node.Annotations, policy.AnnotationScaleDownDisabledBy)
	}

	if equality.Semantic.DeepEqual(node.Spec.Taints, original.Spec.Taints) &&
		maps.Equal(node.Labels, original.Labels) && maps.Equal(node.Annotations, original.Annotations) {
		return false, nil
	}
	if err := r.Client.Patch(ctx, node, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, fmt.Errorf("patching Node %s: %w", node.Name, err)
	}
	return true, nil
}

// report builds the report for one pool's volumes on this node:
// PVs from the cache (by the volume's name), pods from ONE uncached List
// by spec.nodeName -- the controller deliberately runs no Pod informer
// (internal/controller/swap/metrics.go), and this runs only when an event is about
// to be emitted.
func (r *Reconciler) report(ctx context.Context, node *corev1.Node, volumes []*v1alpha1.LocalVolume) policy.Report {
	logger := log.FromContext(ctx)
	pvs := make(map[string]*corev1.PersistentVolume, len(volumes))
	for _, lv := range volumes {
		var pv corev1.PersistentVolume
		switch err := r.Client.Get(ctx, client.ObjectKey{Name: lv.Name}, &pv); {
		case err == nil:
			pvs[lv.Name] = &pv
		case !apierrors.IsNotFound(err):
			logger.Error(err, "reading PersistentVolume for the report", "pv", lv.Name)
		}
	}
	report := policy.RankConsumers(volumes, pvs, policy.TopConsumers)
	var podList corev1.PodList
	if err := r.APIReader.List(ctx, &podList, client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
		logger.Error(err, "listing pods on the node for the report; the terminal-pod hint is omitted")
		return report
	}
	report.Hints = policy.PodHints(podList.Items, report.Consumers)
	return report
}

// emitPoolEvents emits, per evaluated pool and axis, the held
// level against poolEventThresholdsPercent; a rise or a re-emit is a
// Warning PoolNearFull on the Node (mirrored on the LocalVolumeNode)
// carrying the report; a fall is a Normal PoolUsageRecovered.
func (r *Reconciler) emitPoolEvents(node *corev1.Node, lvn *v1alpha1.LocalVolumeNode, verdicts []policy.PoolVerdict,
	statuses map[string]v1alpha1.PoolStatus, poolsByName map[string]*v1alpha1.LocalVolumePool,
	reportFor func(string) policy.Report, now time.Time) {
	for _, v := range verdicts {
		if !v.Evaluated {
			continue
		}
		thresholds := policy.PolicyFor(poolsByName[v.Name]).PoolEventThresholdsPercent
		for _, axis := range []struct {
			name    string
			percent int32
		}{{policy.AxisBlocks, v.Fullness.Blocks}, {policy.AxisInodes, v.Fullness.Inodes}} {
			level := policy.HeldLevel(thresholds, axis.percent)
			change, prev := r.track().Observe(poolKey(node.Name, v.Name, axis.name), level, now)
			switch change {
			case policy.ChangeRose, policy.ChangeReemit:
				msg := poolMessage(node.Name, v, statuses[v.Name], axis.name, axis.percent, level, reportFor(v.Name))
				r.Recorder.Event(node, corev1.EventTypeWarning, policy.EventPoolNearFull, msg)
				r.Recorder.Event(lvn, corev1.EventTypeWarning, policy.EventPoolNearFull, msg)
			case policy.ChangeFell:
				msg := poolRecoveredMessage(node.Name, v, axis.name, axis.percent, prev)
				r.Recorder.Event(node, corev1.EventTypeNormal, policy.EventPoolUsageRecovered, msg)
				r.Recorder.Event(lvn, corev1.EventTypeNormal, policy.EventPoolUsageRecovered, msg)
			}
		}
	}
}

// emitVolumeEvents emits, for each Ready volume whose PV (cached,
// same name) carries a claimRef with a UID, the held level per axis
// against volumeEventThresholdsPercent; a rise or re-emit is a Warning
// on the PVC -- addressed from the claimRef's namespace, name and UID
// with NO PVC read, which is what lands it in the tenant's namespace --
// mirrored on the LocalVolume; a fall is a Normal on both. Every other
// phase, and a PV with no claim UID, gets nothing.
func (r *Reconciler) emitVolumeEvents(ctx context.Context, node *corev1.Node, byPool map[string][]*v1alpha1.LocalVolume,
	poolsByName map[string]*v1alpha1.LocalVolumePool, now time.Time) {
	logger := log.FromContext(ctx)
	for poolName, volumes := range byPool {
		thresholds := policy.PolicyFor(poolsByName[poolName]).VolumeEventThresholdsPercent
		for _, lv := range volumes {
			if lv.Status.Phase != v1alpha1.VolumePhaseReady || lv.Status.RetainedAt != nil || lv.Status.OrphanedAt != nil {
				continue
			}
			var pv corev1.PersistentVolume
			if err := r.Client.Get(ctx, client.ObjectKey{Name: lv.Name}, &pv); err != nil {
				if !apierrors.IsNotFound(err) {
					logger.Error(err, "reading PersistentVolume for the volume event", "pv", lv.Name)
				}
				continue
			}
			ref := pv.Spec.ClaimRef
			if ref == nil || ref.UID == "" {
				continue
			}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: ref.UID}}
			fullness := policy.VolumeFullness(lv)
			for _, axis := range []struct {
				name    string
				percent int32
			}{{policy.AxisBlocks, fullness.Blocks}, {policy.AxisInodes, fullness.Inodes}} {
				level := policy.HeldLevel(thresholds, axis.percent)
				change, prev := r.track().Observe(volumeKey(string(lv.UID), axis.name), level, now)
				switch change {
				case policy.ChangeRose, policy.ChangeReemit:
					reason := policy.EventVolumeNearFull
					if level >= 100 {
						reason = policy.EventVolumeFull
					}
					msg := volumeMessage(lv, node.Name, axis.name, axis.percent, level)
					r.Recorder.Event(pvc, corev1.EventTypeWarning, reason, msg)
					r.Recorder.Event(lv, corev1.EventTypeWarning, reason, msg)
				case policy.ChangeFell:
					msg := volumeRecoveredMessage(lv, node.Name, axis.name, axis.percent, prev)
					r.Recorder.Event(pvc, corev1.EventTypeNormal, policy.EventVolumeUsageRecovered, msg)
					r.Recorder.Event(lv, corev1.EventTypeNormal, policy.EventVolumeUsageRecovered, msg)
				}
			}
		}
	}
}

// SetupWithManager registers the four watches.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("exhaustion").
		For(&corev1.Node{}, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldNode, ok1 := e.ObjectOld.(*corev1.Node)
				newNode, ok2 := e.ObjectNew.(*corev1.Node)
				if !ok1 || !ok2 {
					return true
				}
				return !maps.Equal(oldNode.Labels, newNode.Labels) ||
					oldNode.Annotations[policy.AnnotationScaleDownDisabled] != newNode.Annotations[policy.AnnotationScaleDownDisabled] ||
					oldNode.Annotations[policy.AnnotationScaleDownDisabledBy] != newNode.Annotations[policy.AnnotationScaleDownDisabledBy] ||
					!equality.Semantic.DeepEqual(oldNode.Spec.Taints, newNode.Spec.Taints)
			},
		})).
		Watches(&v1alpha1.LocalVolumeNode{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: obj.GetName()}}}
			})).
		Watches(&v1alpha1.LocalVolume{}, handler.EnqueueRequestsFromMapFunc(r.nodesForVolume),
			builder.WithPredicates(predicate.Funcs{
				UpdateFunc: func(event.UpdateEvent) bool { return false },
			})).
		Watches(&v1alpha1.LocalVolumePool{}, handler.EnqueueRequestsFromMapFunc(r.reportingNodes),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// nodesForVolume maps a LocalVolume Create or Delete to the Nodes that
// carry its identity under its pool's key -- the reaper's volumesForNode
// inverted -- and forgets the volume's tracker keys (a Create has none;
// a Delete's would otherwise leak one entry per deleted volume). The
// Forget on Create is a GUARD, not a cleanup: it keeps the tracker
// correct if a future change lets Updates through the LocalVolume
// watch's predicate (an Update would otherwise re-announce a volume
// under a UID the tracker already holds a level for); today the
// predicate's UpdateFunc returns false, which is what makes the
// Delete-time Forget sufficient on its own.
func (r *Reconciler) nodesForVolume(ctx context.Context, obj client.Object) []reconcile.Request {
	lv, ok := obj.(*v1alpha1.LocalVolume)
	if !ok {
		return nil
	}
	r.track().Forget("volume/" + string(lv.UID) + "/")
	var pool v1alpha1.LocalVolumePool
	if err := r.Client.Get(ctx, client.ObjectKey{Name: lv.Spec.PoolName}, &pool); err != nil {
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Error(err, "reading the pool to map a LocalVolume event", "pool", lv.Spec.PoolName)
		}
		return nil
	}
	if lv.Spec.NodeID == "" {
		return nil
	}
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes, client.MatchingLabels{pools.KeyFor(&pool): lv.Spec.NodeID}); err != nil {
		log.FromContext(ctx).Error(err, "listing Nodes to map a LocalVolume event")
		return nil
	}
	var requests []reconcile.Request
	for _, name := range policy.NodesCarrying(nodes.Items, pools.KeyFor(&pool), lv.Spec.NodeID) {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
	}
	return requests
}

// reportingNodes maps a pool event to every Node with a LocalVolumeNode.
func (r *Reconciler) reportingNodes(ctx context.Context, _ client.Object) []reconcile.Request {
	var list v1alpha1.LocalVolumeNodeList
	if err := r.Client.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "listing LocalVolumeNodes to map a LocalVolumePool event")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: list.Items[i].Name}})
	}
	return requests
}
