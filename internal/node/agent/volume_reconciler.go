// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/hostroot"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// VolumeReconciler drives each LocalVolume this node owns through its
// phase machine: allocate a project ID, create the directory, stamp it,
// apply limits, publish usage — and on deletion, tear it all down.
type VolumeReconciler struct {
	Client client.Client

	// APIReader is uncached, and this controller needs it for two
	// distinct reasons. Identity resolution needs it because the
	// manager's Node cache is field-restricted to this node.
	APIReader client.Reader

	Scheme *runtime.Scheme
	// Recorder is required, not optional: every terminal failure emits a
	// Warning event.
	Recorder record.EventRecorder

	// FS is the quota half of a volume's lifecycle. PoolFS supplies the
	// statfs facts the inode rating derives from.
	FS     VolumeFilesystem
	PoolFS PoolFilesystem

	// Projection maintains /etc/projects and /etc/projid. Required
	// rather than nil-checked: an optional field would leave the branch
	// that skips it untested.
	Projection *ProjectionSyncer

	NodeName     string
	ResyncPeriod time.Duration

	// HostRoot is where the host's root filesystem is mounted in this
	// process's mount namespace: "/host" in the chart's DaemonSet, "" or "/"
	// when the agent runs on the host itself. Every pool and volume path in
	// the API is a host path and is resolved under it before it reaches the
	// filesystem; the API, the descriptors and the /etc/projects projection
	// keep the host path. See internal/node/hostroot.
	HostRoot string

	// projectionMu guards projectionSynced, which records whether this
	// PROCESS has written the projection yet. It is not the same lock as
	// ProjectionSyncer.mu, which guards the files themselves.
	projectionMu     sync.Mutex
	projectionSynced bool
}

// hostPath maps a pool or volume path from the API to where this process
// can reach it.
func (r *VolumeReconciler) hostPath(apiPath string) string {
	return hostroot.Resolve(r.HostRoot, apiPath)
}

func (r *VolumeReconciler) resyncPeriod() time.Duration {
	if r.ResyncPeriod > 0 {
		return r.ResyncPeriod
	}
	return DefaultResyncPeriod
}

// Reconcile drives one volume.
func (r *VolumeReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("volume", req.Name)

	var volume v1alpha1.LocalVolume
	if err := r.Client.Get(ctx, req.NamespacedName, &volume); err != nil {
		// Gone: our finalizer already ran, or it was never ours.
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	published, err := r.ownNode(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	if publishedElsewhere(&volume, published) {
		return reconcile.Result{}, nil
	}

	identity, assignedPools, err := r.nodeContext(ctx)
	if err != nil {
		var identityErr *IdentityError
		if errors.As(err, &identityErr) {
			// The node's own Ready condition already carries this and
			// names the remedy. There is nothing
			// volume-specific to add, and no amount of retrying fixes a
			// missing label — so defer quietly rather than writing the
			// same fault onto every volume on the node.
			logger.Info("cannot resolve this node's identity; deferring",
				"reason", identityErr.Reason, "message", identityErr.Message)
			return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
		}
		return reconcile.Result{}, err
	}

	// Ownership is the VALUE of the pool's nodeIdentityKey, which under a
	// custom key is not the node's name. This cannot be a
	// field selector: custom selectable fields on CRDs need Kubernetes
	// 1.30+ and our floor is 1.27, so every LocalVolume in the cluster reaches
	// this reconciler. The published identity above rules most of them out;
	// this comparison, on a Node read past the cache, is the one that decides.
	if volume.Spec.NodeID != identity.NodeID {
		return reconcile.Result{}, nil
	}

	// Under a duplicate identity both agents claim this very object and
	// each provisions it against its own disk. MaxConcurrentReconciles: 1
	// cannot serialize project ID allocation across processes.
	duplicate, err := r.duplicateIdentityFault(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	if duplicate != "" {
		logger.Info("this node's identity is duplicated; deferring",
			"reason", ReasonDuplicateNodeIdentity, "message", duplicate)
		return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
	}

	pool := poolNamed(assignedPools, volume.Spec.PoolName)

	// Ahead of BOTH the release path and the provision path, because both
	// act on spec.path as root: provision chmods it to 0777, release
	// os.RemoveAll's it. Nothing else constrains the field — the CRD only
	// requires it to be absolute, and the webhook table covers
	// LocalVolume DELETE alone — so a volume naming /var/lib/kubelet
	// would otherwise be claimed, widened and eventually erased.
	if pool != nil && !pools.PathWithin(pool.Spec.Path, volume.Spec.Path) {
		return r.fail(ctx, &volume, ReasonVolumePathOutsidePool, fmt.Sprintf(
			"spec.path %s does not lie inside pool %q at %s; the agent will not "+
				"create, chmod or remove a directory outside the pool it owns",
			volume.Spec.Path, pool.Name, pool.Spec.Path))
	}

	if !volume.DeletionTimestamp.IsZero() {
		result, err := r.release(ctx, &volume, pool)
		if err == nil && !controllerutil.ContainsFinalizer(&volume, FinalizerNodeCleanup) {
			// The finalizer came off, so this volume's allocation is
			// gone and its line has to go with it.
			r.syncProjection(ctx, identity, assignedPools)
		}
		return result, err
	}

	// The finalizer goes on before any filesystem work. The reverse order
	// has a window in which a directory exists that nothing is obliged to
	// clean up.
	if !controllerutil.ContainsFinalizer(&volume, FinalizerNodeCleanup) {
		controllerutil.AddFinalizer(&volume, FinalizerNodeCleanup)
		if err := r.Client.Update(ctx, &volume); err != nil {
			return reconcile.Result{}, fmt.Errorf(
				"adding the cleanup finalizer to %s: %w", volume.Name, err)
		}
	}

	// A legacy-GC cleanup record is never provisioned. It exists
	// only to carry the finalizer above, so that DELETING it runs the
	// release path below -- which is what actually removes the legacy
	// directory.
	if volume.Spec.LegacyCleanup {
		return reconcile.Result{}, nil
	}

	// Failed is terminal within the agent. Both routes into
	// it are cases where continuing would overwrite another allocator's
	// quota or present empty storage to a workload expecting its data.
	if volume.Status.Phase == v1alpha1.VolumePhaseFailed {
		return reconcile.Result{}, nil
	}

	if pool == nil {
		return r.fault(ctx, &volume, ReasonPoolNotFound, fmt.Sprintf(
			"pool %q is not assigned to this node; it may not exist, or its "+
				"nodeSelector may not match", volume.Spec.PoolName))
	}

	// Captured before provisioning so the projection is rewritten only
	// when the set of allocations on this node actually changed. Two
	// node-global files rewritten on every resync of every volume is
	// churn for no information.
	previousProjectID := volume.Status.ProjectID

	result, err := r.provision(ctx, &volume, pool)
	// The suppression above is right for a resync and wrong for the first
	// pass after the process starts: every volume the node already has
	// carries its ID in status, so nothing differs and no sync ever
	// fires. Where /etc is the container's ephemeral filesystem, both
	// files then stay empty until the next NEW volume is created —
	// defeating the projection's purpose for exactly the operator
	// debugging an existing pool.
	if err == nil && (volume.Status.ProjectID != previousProjectID || r.projectionNeverSynced()) {
		r.syncProjection(ctx, identity, assignedPools)
	}
	return result, err
}

// projectionNeverSynced reports whether this process has yet written the
// projection.
func (r *VolumeReconciler) projectionNeverSynced() bool {
	r.projectionMu.Lock()
	defer r.projectionMu.Unlock()
	return !r.projectionSynced
}

// nodeContext resolves this node's identity and the pools assigned to it.
func (r *VolumeReconciler) nodeContext(ctx context.Context) (
	*Identity, []v1alpha1.LocalVolumePool, error,
) {
	var node corev1.Node
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: r.NodeName}, &node); err != nil {
		return nil, nil, fmt.Errorf("reading own Node %q: %w", r.NodeName, err)
	}

	var poolList v1alpha1.LocalVolumePoolList
	if err := r.Client.List(ctx, &poolList); err != nil {
		return nil, nil, fmt.Errorf("listing pools: %w", err)
	}
	selected := pools.Select(poolList.Items, node.Labels)

	key, err := IdentityKeyFor(selected)
	if err != nil {
		return nil, nil, err
	}
	identity, err := ResolveIdentity(&node, key)
	if err != nil {
		return nil, nil, err
	}
	return identity, selected, nil
}

// duplicateIdentityFault reads NodeReconciler's split-brain verdict off
// this node's own LocalVolumeNode, returning the condition message when
// one stands and "" otherwise.
func (r *VolumeReconciler) duplicateIdentityFault(ctx context.Context) (string, error) {
	node, err := r.ownNode(ctx)
	if err != nil || node == nil {
		return "", err
	}

	condition := meta.FindStatusCondition(node.Status.Conditions, ConditionReady)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != ReasonDuplicateNodeIdentity {
		return "", nil
	}
	if condition.Message == "" {
		// The reason alone is still a verdict; do not let an empty
		// message read as "no duplicate".
		return ReasonDuplicateNodeIdentity, nil
	}
	return condition.Message, nil
}

// poolNamed finds a volume's pool among those assigned to this node.
func poolNamed(pools []v1alpha1.LocalVolumePool, name string) *v1alpha1.LocalVolumePool {
	for i := range pools {
		if pools[i].Name == name {
			return &pools[i]
		}
	}
	return nil
}

// syncProjection refreshes /etc/projects and /etc/projid.
func (r *VolumeReconciler) syncProjection(
	ctx context.Context, identity *Identity, pools []v1alpha1.LocalVolumePool,
) {
	logger := log.FromContext(ctx)

	// Claimed here rather than at the call site so every path that syncs
	// — including the release path — retires the once-per-process
	// rebuild. Set before the write, not after: a sync that fails is
	// logged and swallowed, and retrying it on every resync forever
	// would be the churn the suppression exists to avoid.
	r.projectionMu.Lock()
	r.projectionSynced = true
	r.projectionMu.Unlock()

	var volumes v1alpha1.LocalVolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		logger.Error(err, "listing volumes for the xfs_quota projection")
		return
	}
	err := r.Projection.Sync(pools, volumes.Items, identity.NodeID)
	switch {
	case errors.Is(err, ErrProjectionReadOnly):
		logger.Info("not maintaining the xfs_quota projection: its directory is read-only; "+
			"quotas are unaffected, xfs_quota reports show project IDs instead of volume names",
			"projects", r.Projection.ProjectsPath, "projid", r.Projection.ProjidPath, "error", err.Error())
	case err != nil:
		logger.Error(err, "writing the xfs_quota projection",
			"projects", r.Projection.ProjectsPath, "projid", r.Projection.ProjidPath)
	}
}

// FaultRetryDelay is how soon a volume that has just run into a problem is
// tried again. Most problems are over by then, and until one is the volume
// cannot be mounted. One that is still there waits for the resync period.
const FaultRetryDelay = time.Second

// faultRetry decides when to try again after a fault with the given reason. It
// reads the condition the last pass left, so it must run before writeStatus
// replaces it.
func (r *VolumeReconciler) faultRetry(volume *v1alpha1.LocalVolume, reason string) time.Duration {
	ready := meta.FindStatusCondition(volume.Status.Conditions, ConditionReady)
	if ready != nil && ready.Reason == reason {
		return r.resyncPeriod()
	}
	return min(FaultRetryDelay, r.resyncPeriod())
}

// fault records a recoverable problem and schedules a retry.
func (r *VolumeReconciler) fault(
	ctx context.Context, volume *v1alpha1.LocalVolume, reason, message string,
) (reconcile.Result, error) {
	retry := r.faultRetry(volume, reason)
	volume.Status.Phase = v1alpha1.VolumePhasePending
	if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, reason, message); err != nil {
		return reconcile.Result{}, err
	}
	// The label mirrors status.exceedsRequest, and provision computes
	// that field before the descriptor write that can fault out here — so
	// a fault after applyUsage persists a new value while leaving the
	// label showing the old one, in both directions. Called after
	// writeStatus for the ordering reason syncLabels documents.
	if err := r.syncLabels(ctx, volume, false); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: retry}, nil
}

// fail moves a volume to the terminal Failed phase and does not requeue.
func (r *VolumeReconciler) fail(
	ctx context.Context, volume *v1alpha1.LocalVolume, reason, message string,
) (reconcile.Result, error) {
	r.Recorder.Event(volume, corev1.EventTypeWarning, reason, message)

	volume.Status.Phase = v1alpha1.VolumePhaseFailed
	if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, reason, message); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

// writeStatus publishes the status subresource with the Ready condition
// set.
func (r *VolumeReconciler) writeStatus(
	ctx context.Context, volume *v1alpha1.LocalVolume,
	status metav1.ConditionStatus, reason, message string,
) error {
	volume.Status.ObservedGeneration = volume.Generation
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type:               ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: volume.Generation,
	})
	if err := r.Client.Status().Update(ctx, volume); err != nil {
		return fmt.Errorf("updating %s status: %w", volume.Name, err)
	}
	return nil
}

// SetupWithManager registers the controller. Both watches are filtered: see
// volumeNeedsPass and identityEvents.
func (r *VolumeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return builder.ControllerManagedBy(mgr).
		Named("localvolume").
		For(&v1alpha1.LocalVolume{}, builder.WithPredicates(volumeEvents())).
		Watches(&v1alpha1.LocalVolumeNode{}, handler.EnqueueRequestsFromMapFunc(r.volumesForIdentityOf),
			builder.WithPredicates(r.identityEvents())).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
