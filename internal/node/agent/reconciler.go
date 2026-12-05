// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/hostroot"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// DefaultResyncPeriod is how often capacity is re-read. Filesystem usage
// changes with no corresponding API event, so a timer is the only thing
// that refreshes it.
const DefaultResyncPeriod = 60 * time.Second

// DefaultDuplicateScanInterval is how often the peer scan re-runs.
const DefaultDuplicateScanInterval = 10 * time.Minute

// NodeReconciler publishes this node's LocalVolumeNode.
type NodeReconciler struct {
	Client client.Client

	// APIReader is uncached. Identity resolution needs it: the manager's
	// Node cache is field-selector-restricted to this node, so a cached
	// List by label would return only ourselves and the split-brain check
	// would silently never fire.
	APIReader client.Reader

	Scheme       *runtime.Scheme
	FS           PoolFilesystem
	NodeName     string
	ResyncPeriod time.Duration

	// HostRoot is where the host's root filesystem is mounted in this
	// process's mount namespace; see VolumeReconciler.HostRoot.
	HostRoot string

	// DuplicateScanInterval bounds how often the cluster-wide peer scan
	// runs. It is an uncached List of every Node, so at resync cadence it
	// is O(n^2) against etcd for an answer that changes almost never —
	// but the literal "at startup" never re-detects a duplicate
	// that appears later. A bounded re-check is the middle.
	DuplicateScanInterval time.Duration

	lastDuplicateScan time.Time
	// lastScannedIdentity is identity.Key + "=" + identity.NodeID as of the
	// last scan. It keys duplicateFault to the identity it was computed
	// for, so a relabelled node picks up a fresh verdict immediately
	// instead of reporting a stale one — favourable or not — for up to
	// DuplicateScanInterval.
	lastScannedIdentity string
	duplicateFault      error

	// ready holds the last reconcile's verdict for the readiness probe.
	// The agent stays alive when it cannot serve — a dead agent cannot
	// explain itself and lets its status go stale, the least debuggable
	// outcome available.
	mu         sync.RWMutex
	reconciled bool
	ready      error
}

// ReadyCheck is a healthz.Checker over the last reconcile's verdict.
func (r *NodeReconciler) ReadyCheck(*http.Request) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if !r.reconciled {
		return errors.New("no reconcile has completed yet")
	}
	return r.ready
}

func (r *NodeReconciler) setReady(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reconciled = true
	r.ready = err
}

func (r *NodeReconciler) resyncPeriod() time.Duration {
	if r.ResyncPeriod > 0 {
		return r.ResyncPeriod
	}
	return DefaultResyncPeriod
}

func (r *NodeReconciler) duplicateScanInterval() time.Duration {
	if r.DuplicateScanInterval > 0 {
		return r.DuplicateScanInterval
	}
	return DefaultDuplicateScanInterval
}

// Reconcile runs one full pass. The request is ignored: there is exactly
// one object this agent owns.
func (r *NodeReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("node", r.NodeName)

	// Read through the uncached reader, and read once: pool selection
	// needs the labels, identity resolution needs the same object, and
	// publish needs the UID for the ownerReference.
	var node corev1.Node
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: r.NodeName}, &node); err != nil {
		err = fmt.Errorf("reading own Node %q: %w", r.NodeName, err)
		r.setReady(err)
		return reconcile.Result{}, err
	}

	// The pool root records decide whether a missing root may be created,
	// so read them uncached: a stale copy that lacks a record would let the
	// agent recreate a root it has already seen.
	var previous v1alpha1.LocalVolumeNode
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: r.NodeName}, &previous); client.IgnoreNotFound(err) != nil {
		err = fmt.Errorf("reading LocalVolumeNode %q: %w", r.NodeName, err)
		r.setReady(err)
		return reconcile.Result{}, err
	}

	status, extra, fault, err := r.observe(ctx, &node, previous.Status.PoolRoots)
	if err != nil {
		// A genuine API or programming failure, as distinct from a
		// configuration fault we are reporting. Let the controller back
		// off and retry.
		r.setReady(err)
		return reconcile.Result{}, err
	}

	if err := r.publish(ctx, &node, status, fault, extra...); err != nil {
		r.setReady(err)
		return reconcile.Result{}, err
	}

	r.setReady(fault)
	if fault != nil {
		logger.Info("node is not ready to serve volumes",
			"reason", ReasonForError(fault), "message", fault.Error())
	}

	return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
}

// observe builds the desired status.
func (r *NodeReconciler) observe(ctx context.Context, node *corev1.Node, roots []v1alpha1.PoolRootRecord) (
	status v1alpha1.LocalVolumeNodeStatus, conditions []metav1.Condition, fault error, err error,
) {
	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		return status, nil, nil, fmt.Errorf("listing pools: %w", err)
	}

	selected := pools.Select(poolList.Items, node.Labels)

	identityKey, keyErr := IdentityKeyFor(selected)
	if keyErr != nil {
		// The identity key itself is in dispute, so there is no candidate
		// NodeID to publish — but the pools were selected and are known, so
		// name them with capacity zeroed.
		return faultStatus(selected, ""), []metav1.Condition{inodeCapacityConditionUnknown(), capacityCriticalConditionUnknown()}, keyErr, nil
	}

	// Resolution is now pure label reading — no API call, so it stays on
	// every reconcile and a relabelled node is picked up immediately.
	identity, identityResolveErr := ResolveIdentity(node, identityKey)
	if identityResolveErr != nil {
		var identityErr *IdentityError
		if errors.As(identityResolveErr, &identityErr) {
			// Only NodeIdentityUnresolved can reach here now that the
			// duplicate scan has moved out, and by definition it has no
			// identity to report.
			return faultStatus(selected, ""), []metav1.Condition{inodeCapacityConditionUnknown(), capacityCriticalConditionUnknown()}, identityResolveErr, nil
		}
		return status, nil, nil, identityResolveErr
	}

	// The scan is a cluster-wide uncached List, so it runs on its own
	// interval rather than every reconcile. The verdict it produced is
	// reported in between — a throttled check that also stopped reporting
	// would leave a split-brain node looking healthy for ten minutes.
	scanned := identity.Key + "=" + identity.NodeID
	if scanned != r.lastScannedIdentity || time.Since(r.lastDuplicateScan) >= r.duplicateScanInterval() {
		scanErr := ScanForDuplicateIdentity(ctx, r.APIReader, identity)
		var identityErr *IdentityError
		if scanErr != nil && !errors.As(scanErr, &identityErr) {
			// A genuine API failure. Leave the previous verdict standing
			// and do not advance the clock or the scanned identity,
			// rather than treating an apiserver blip as "no duplicate".
			return status, nil, nil, scanErr
		}
		r.duplicateFault = scanErr
		r.lastDuplicateScan = time.Now()
		r.lastScannedIdentity = scanned
	}
	if r.duplicateFault != nil {
		return faultStatus(selected, identity.NodeID), []metav1.Condition{inodeCapacityConditionUnknown(), capacityCriticalConditionUnknown()}, r.duplicateFault, nil
	}

	// Volume aggregation's input. This List is served from the manager's
	// cache, which is NOT restricted for LocalVolume: VolumeReconciler
	// does For(&LocalVolume{}) with no selector, so every agent already
	// caches every volume in the cluster and this costs nothing beyond
	// what is already paid.
	var volumeList v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumeList); err != nil {
		return status, nil, nil, fmt.Errorf("listing volumes: %w", err)
	}
	mine := volumesForIdentity(volumeList.Items, identity.NodeID)

	// Inspect every pool. The first fault fails the node, but every pool
	// is still inspected and reported so an operator sees the whole
	// picture rather than one fault at a time.
	now := metav1.Now()
	poolStatuses := make([]v1alpha1.PoolStatus, 0, len(selected))
	for _, pool := range selected {
		facts, inspectErr := r.inspectOrCreate(ctx, pool, roots, mine)
		if inspectErr == nil {
			roots = addRoot(roots, pool.Spec.Path, now)
		}
		if inspectErr != nil {
			facts = nil
			if fault == nil {
				fault = fmt.Errorf("pool %q at %s: %w", pool.Name, pool.Spec.Path, inspectErr)
			}
		}
		poolStatuses = append(poolStatuses, PoolStatusFor(pool, facts, mine))
	}

	status = Rollup(poolStatuses)
	status.NodeID = identity.NodeID
	status.Pools = poolStatuses
	status.PoolRoots = roots
	status.ObservedAt = now

	return status, []metav1.Condition{inodeCapacityCondition(selected, poolStatuses), capacityCriticalCondition(selected, poolStatuses)}, fault, nil
}

// inodeCapacityCondition renders the oversubscription warning for a pass where pools
// WERE inspected (possibly only some of them; InodeOversubscription
// itself skips any status with no FilesystemID).
func inodeCapacityCondition(
	pools []v1alpha1.LocalVolumePool, statuses []v1alpha1.PoolStatus,
) metav1.Condition {
	condition := metav1.Condition{
		Type:    ConditionInodeCapacityOversubscribed,
		Status:  metav1.ConditionFalse,
		Reason:  ReasonWithinEstimate,
		Message: "inode limits are within every filesystem's estimate",
	}
	if over := InodeOversubscription(pools, statuses); len(over) > 0 {
		condition.Status = metav1.ConditionTrue
		condition.Reason = ReasonSumOfLimitsExceedsEstimate
		condition.Message = DescribeOversubscription(over)
	}
	return condition
}

// inodeCapacityConditionUnknown is that warning for the three
// observe() paths raised BEFORE pool inspection begins: an IdentityKeyFor
// conflict, a ResolveIdentity fault, and a confirmed duplicate identity.
// None of them have a comparison to report.
func inodeCapacityConditionUnknown() metav1.Condition {
	return metav1.Condition{
		Type:    ConditionInodeCapacityOversubscribed,
		Status:  metav1.ConditionUnknown,
		Reason:  ReasonNotEvaluated,
		Message: "no filesystem was inspected before this fault was reported",
	}
}

// volumesForIdentity narrows a cluster-wide list to the volumes this node
// owns.
func volumesForIdentity(volumes []v1alpha1.LocalVolume, nodeID string) []v1alpha1.LocalVolume {
	out := make([]v1alpha1.LocalVolume, 0, len(volumes))
	for _, volume := range volumes {
		if volume.Spec.NodeID == nodeID {
			out = append(out, volume)
		}
	}
	return out
}

// faultStatus builds the status for an identity fault raised before pool
// inspection begins: IdentityKeyFor conflicts and ResolveIdentity failures.
func faultStatus(selected []v1alpha1.LocalVolumePool, nodeID string) v1alpha1.LocalVolumeNodeStatus {
	poolStatuses := make([]v1alpha1.PoolStatus, 0, len(selected))
	for _, pool := range selected {
		poolStatuses = append(poolStatuses, PoolStatusFor(pool, nil, nil))
	}

	status := Rollup(poolStatuses)
	status.NodeID = nodeID
	status.Pools = poolStatuses
	status.ObservedAt = metav1.Now()
	return status
}

// publish writes the status, creating the object and its ownerReference on
// first pass.
func (r *NodeReconciler) publish(
	ctx context.Context, node *corev1.Node,
	desired v1alpha1.LocalVolumeNodeStatus, fault error, extra ...metav1.Condition,
) error {
	lvn := &v1alpha1.LocalVolumeNode{}
	lvn.Name = r.NodeName

	// The ownerReference is what garbage-collects this object when the
	// Node goes away, which is why this CRD needs no reaper.
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, lvn, func() error {
		return controllerutil.SetOwnerReference(node, lvn, r.Scheme)
	}); err != nil {
		return fmt.Errorf("ensuring LocalVolumeNode %q: %w", r.NodeName, err)
	}

	// Carry the existing conditions forward so SetStatusCondition can
	// preserve lastTransitionTime when nothing changed. Rebuilding from
	// empty would reset it on every resync and destroy the only record of
	// when the node actually broke.
	desired.Conditions = lvn.Status.Conditions

	// Pool root records are only ever added. The fault paths in observe
	// publish none of their own, so merging keeps what is already there.
	desired.PoolRoots = mergeRoots(lvn.Status.PoolRoots, desired.PoolRoots)

	condition := metav1.Condition{
		Type:    ConditionReady,
		Status:  metav1.ConditionTrue,
		Reason:  ReasonReady,
		Message: "all assigned pools are usable",
	}
	if fault != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = ReasonForError(fault)
		condition.Message = fault.Error()
	}
	meta.SetStatusCondition(&desired.Conditions, condition)
	for _, extraCondition := range extra {
		meta.SetStatusCondition(&desired.Conditions, extraCondition)
	}

	lvn.Status = desired
	if err := r.Client.Status().Update(ctx, lvn); err != nil {
		return fmt.Errorf("updating LocalVolumeNode %q status: %w", r.NodeName, err)
	}
	return nil
}

// SetupWithManager registers the reconciler.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toSelf := handler.EnqueueRequestsFromMapFunc(
		func(context.Context, client.Object) []reconcile.Request {
			return []reconcile.Request{{
				NamespacedName: client.ObjectKey{Name: r.NodeName},
			}}
		},
	)

	// The LocalVolume watch is what keeps the capacity admission decision
	// fresh. The controller reads LocalVolumeNode through an uncached
	// APIReader, but an uncached read of a stale object is still stale: the
	// reservation a CreateVolume books becomes visible to the next admission
	// only once this agent republishes.
	return builder.ControllerManagedBy(mgr).
		Named("localvolumenode").
		Watches(&v1alpha1.LocalVolumePool{}, toSelf).
		Watches(&corev1.Node{}, toSelf).
		Watches(&v1alpha1.LocalVolume{}, toSelf,
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// hostPath maps a pool path from the API to where this process can reach it.
func (r *NodeReconciler) hostPath(apiPath string) string {
	return hostroot.Resolve(r.HostRoot, apiPath)
}
