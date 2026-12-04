// SPDX-License-Identifier: Apache-2.0

// Package grow implements GrowToActual: it raises an adopted volume's request
// (and, where needed, its inode ratio) to cover what is already on disk, so the
// admission guard will admit the Account->Enforce transition. It is the one
// place this subsystem writes into a tenant's own namespace.
package grow

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// Event reasons, local to this package: nothing outside keys on these strings.
const (
	reasonStorageClassNotExpandable = "StorageClassNotExpandable"
	reasonPVCNotBound               = "PVCNotBound"
	reasonInodeRatioClamped         = "InodeRatioClamped"
	reasonInodeCapacityUnpublished  = "InodeCapacityUnpublished"
	reasonGrown                     = "GrowToActual"
	reasonPoolOvercommitted         = "PoolOvercommitted"
)

// byteMarginUnit and inodeMarginUnit are the rounding units GrowHeadroomBytes
// and GrowHeadroomInodes use.
const (
	byteMarginUnit  int64 = 1 << 30 // 1 GiB
	inodeMarginUnit int64 = 1024
)

// bytesPerGiB mirrors internal/linux/quota's constant of the same value, restated
// rather than imported because internal/linux/quota carries //go:build linux files
// using unsafe and this package links into the controller binary everywhere.
const bytesPerGiB uint64 = 1 << 30

// inodeRatioCeiling mirrors internal/node/agent/capacity.go, restated for the
// same reason bytesPerGiB is. effectiveInodeRatio substitutes it for
// maxInodeLimitPerGiB when the pool leaves that unset, so InForceInodeRatio
// must apply the identical substitution.
const inodeRatioCeiling int64 = 262144

// DefaultResyncPeriod is how often a refusal that resolves without a human
// touching this LocalVolume again is retried when ResyncPeriod is zero.
const DefaultResyncPeriod = 60 * time.Second

// Reconciler implements GrowToActual.
type Reconciler struct {
	Client    client.Client
	APIReader client.Reader
	Recorder  record.EventRecorder

	// ResyncPeriod governs the retry timer for every refusal growInodeRatio and
	// reconcilePVC can produce. All four are timed, because the remedy for the
	// two that name a human is a write to a different object this reconciler does
	// not watch, and an idle LocalVolume produces no watch event of its own — the
	// apiserver skips persisting the node agent's content-identical status write.
	ResyncPeriod time.Duration
}

func (r *Reconciler) resyncPeriod() time.Duration {
	if r.ResyncPeriod > 0 {
		return r.ResyncPeriod
	}
	return DefaultResyncPeriod
}

// Reconcile reads the volume, decides whether GrowToActual applies, computes the
// target, keeps the pool's inode ceiling and the PVC honest (refusing the whole
// transition if either will not allow it), writes the grown spec, then clears
// the label.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	// Read uncached: internal/controller/csi's ControllerExpandVolume also writes
	// spec.requestedBytes and the node agent's syncLabels deletes the enforcement
	// label, so the informer can be behind on fields this function depends on.
	// Growing from a stale request computes headroom against the wrong size, and
	// acting on a label a node has already cleared re-runs a grow nobody asked for.
	var volume v1alpha1.LocalVolume
	switch err := r.APIReader.Get(ctx, req.NamespacedName, &volume); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, nil
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("reading LocalVolume %s: %w", req.Name, err)
	}

	// Return unless GrowToActual. An unparsable label value is swallowed rather
	// than reported: rejecting a typo is the admission guard's job, at write time.
	if policy, err := enforcement.PolicyFor(volume.Labels); err != nil || policy != enforcement.PolicyGrowToActual {
		return reconcile.Result{}, nil
	}

	// Refuse unless Adopted, Account and the walk is complete — a request computed
	// from incomplete usage is as wrong as a transition approved from it. Both are
	// left completely untouched, label included, since an operator may have set it
	// before realising it does not apply.
	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted || volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		return reconcile.Result{}, nil
	}

	usage := enforcement.UsageFromStatus(&volume)
	verdict := enforcement.Evaluate(usage, enforcement.LimitsFor(&volume))

	switch verdict.Refusal {
	case enforcement.RefusalNone:
		// Usage already fits under the current request, so only the label is stale.
		// Clearing it alone lets a volume grown by an earlier pass converge without
		// touching spec or the tenant's PVC.
		return reconcile.Result{}, r.clearLabel(ctx, &volume)

	case enforcement.RefusalUsageNotFinal, enforcement.RefusalUsageUnknown:
		// Stamping, or a volume no node agent has ever reconciled. The label stays:
		// the node agent's status write when the walk completes re-fires this
		// predicate. V(1) because a long walk re-triggers this on every update.
		logger.V(1).Info("GrowToActual waiting for final usage",
			"volume", volume.Name, "refusal", verdict.Refusal, "phase", volume.Status.Phase)
		return reconcile.Result{}, nil
	}

	// Compute the target before touching anything: the PVC check below refuses the
	// whole transition, and there is nothing to gain from mutating the tenant's PVC
	// before knowing whether the class or the pool's inode ceiling will allow it.
	targetBytes := volume.Spec.RequestedBytes
	if grown := GrowHeadroomBytes(usage.Bytes); grown > targetBytes {
		targetBytes = grown
	}

	newRatio, fetchedPool, fetchedNodeStatus, refused, requeueAfter, err := r.growInodeRatio(ctx, &volume, targetBytes, usage, verdict)
	if err != nil {
		return reconcile.Result{}, err
	}
	if refused {
		return reconcile.Result{RequeueAfter: requeueAfter}, nil
	}

	if volume.Spec.Claim != nil {
		refused, requeueAfter, err := r.reconcilePVC(ctx, &volume, targetBytes)
		if err != nil {
			return reconcile.Result{}, err
		}
		if refused {
			return reconcile.Result{RequeueAfter: requeueAfter}, nil
		}
	}

	oldBytes, oldRatio := volume.Spec.RequestedBytes, volume.Spec.InodeLimitPerGiB
	volume.Spec.RequestedBytes = targetBytes
	volume.Spec.InodeLimitPerGiB = newRatio
	delete(volume.Labels, enforcement.Label)
	if err := r.Client.Update(ctx, &volume); err != nil {
		return reconcile.Result{}, fmt.Errorf("writing grown spec for volume %s: %w", volume.Name, err)
	}

	// Guarded on an actual delta on either axis, so a pass that changes neither
	// does not report "raised requestedBytes from N to N". The overcommit check is
	// nested inside for the same reason.
	if volume.Spec.RequestedBytes != oldBytes || volume.Spec.InodeLimitPerGiB != oldRatio {
		// Name only the axis that actually changed, or a bytes-only grow also prints
		// "inodeLimitPerGiB from 0 to 0" on every ordinary pass.
		var parts []string
		if volume.Spec.RequestedBytes != oldBytes {
			parts = append(parts, fmt.Sprintf("requestedBytes from %d to %d bytes (usedBytes %d)",
				oldBytes, volume.Spec.RequestedBytes, usage.Bytes))
		}
		if volume.Spec.InodeLimitPerGiB != oldRatio {
			parts = append(parts, fmt.Sprintf("inodeLimitPerGiB from %d to %d (inodesUsed %d)",
				oldRatio, volume.Spec.InodeLimitPerGiB, usage.Inodes))
		}
		r.Recorder.Event(&volume, corev1.EventTypeWarning, reasonGrown, fmt.Sprintf(
			"GrowToActual raised %s, to admit the Account->Enforce transition",
			strings.Join(parts, " and ")))

		// Warns, never refuses: the bytes are already on disk, so raising the request
		// books reality rather than allocating anything new.
		if r.poolOvercommitted(ctx, &volume, oldBytes, fetchedPool, fetchedNodeStatus) {
			r.Recorder.Event(&volume, corev1.EventTypeWarning, reasonPoolOvercommitted, fmt.Sprintf(
				"the grown reservation for volume %s pushes pool %q past its currently allocatable "+
					"capacity on node %q; the request is NOT refused because the bytes are already on "+
					"disk, but the pool may need more capacity soon",
				volume.Name, volume.Spec.PoolName, volume.Spec.NodeID))
		}
	}

	return reconcile.Result{}, nil
}

// growInodeRatio decides the inode axis of the target and, where an explicit
// override is genuinely needed, checks it against the pool's own inode ceiling
// before Reconcile writes anything. It returns the LocalVolumePool and
// PoolStatus it fetched (nil when it never needed them) so Reconcile can hand
// them to poolOvercommitted instead of re-reading them.
func (r *Reconciler) growInodeRatio(
	ctx context.Context, volume *v1alpha1.LocalVolume, targetBytes int64,
	usage enforcement.Usage, verdict enforcement.Verdict,
) (
	ratio int64, pool *v1alpha1.LocalVolumePool, nodeStatus *v1alpha1.PoolStatus,
	refused bool, requeueAfter time.Duration, err error,
) {
	ratio = volume.Spec.InodeLimitPerGiB
	if verdict.ShortfallInodes <= 0 {
		return ratio, nil, nil, false, 0, nil
	}

	pool, nodeStatus, err = r.poolAndNodeStatus(ctx, volume)
	if err != nil {
		return 0, nil, nil, false, 0, err
	}

	targetInodes := GrowHeadroomInodes(usage.Inodes)
	known, exact := InForceInodeRatio(volume, pool, nodeStatus)
	if !exact {
		r.Recorder.Event(volume, corev1.EventTypeWarning, reasonInodeCapacityUnpublished, fmt.Sprintf(
			"cannot grow volume %s yet: node %q has not published its resolved inode ratio for "+
				"pool %q; retrying once it has. The %s label is left in place, so no re-labelling "+
				"is needed",
			volume.Name, volume.Spec.NodeID, volume.Spec.PoolName, enforcement.Label))
		// A self-driven retry, because the event this branch waits for does not
		// re-enter this reconciler: SetupWithManager watches LocalVolume only, and
		// the node's own 60s pass over an idle volume bumps no resourceVersion. The
		// branch is ordinary rather than exotic — every NotReady node refuses every
		// labelled volume on it.
		return ratio, pool, nodeStatus, true, r.resyncPeriod(), nil
	}

	if ProjectedInodeRating(known, targetBytes) >= targetInodes {
		// The byte grow alone already covers the target under a ratio we know is in
		// force. See the doc above for why an override here would make things worse.
		return ratio, pool, nodeStatus, false, 0, nil
	}

	// There is no `if known > candidate` guard here: reaching this line proves
	// known < candidate, since ProjectedInodeRating is monotonic in its ratio and
	// RequiredInodeRatio always clears its own projection (pinned by
	// TestRequiredInodeRatioAlwaysClearsItsOwnProjection).
	candidate := RequiredInodeRatio(targetBytes, targetInodes)

	// max == 0 reads as "no clamp", the same guard volumeInodeRatio uses, though
	// the CRD default of 262144 means a real pool essentially never has it unset.
	if max := pool.Spec.MaxInodeLimitPerGiB; max > 0 && candidate > max {
		r.Recorder.Event(volume, corev1.EventTypeWarning, reasonInodeRatioClamped, fmt.Sprintf(
			"cannot grow volume %s to cover its observed inode usage: pool %q caps "+
				"spec.inodeLimitPerGiB at %d, but covering %d inodesUsed with margin needs at "+
				"least %d. Run `kubectl patch localvolumepool %s -p "+
				"'{\"spec\":{\"maxInodeLimitPerGiB\":%d}}'` and retry; the %s label is left in "+
				"place, so no re-labelling is needed",
			volume.Name, pool.Name, max, usage.Inodes, candidate, pool.Name, candidate, enforcement.Label))
		// Timed, because the remedy this event names patches the LocalVolumePool —
		// an object this reconciler does not watch — and nothing carries that write
		// back here. The Warning re-firing once per resync is the accepted cost.
		return ratio, pool, nodeStatus, true, r.resyncPeriod(), nil
	}

	if candidate > ratio {
		ratio = candidate
	}
	return ratio, pool, nodeStatus, false, 0, nil
}

// poolAndNodeStatus resolves the LocalVolumePool a volume names and, when it
// can, that volume's node's published PoolStatus for it — the single node walk
// growInodeRatio and poolOvercommitted both need, done once per pass.
func (r *Reconciler) poolAndNodeStatus(
	ctx context.Context, volume *v1alpha1.LocalVolume,
) (pool *v1alpha1.LocalVolumePool, nodeStatus *v1alpha1.PoolStatus, err error) {
	// Read uncached, as Reconcile does for the volume. InForceInodeRatio calls this
	// object exact the moment it is read, and through the informer that is false:
	// a pool edit reaches the cache milliseconds after etcd, and this package's own
	// clamp event tells operators to patch the pool and retry.
	pool = &v1alpha1.LocalVolumePool{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: volume.Spec.PoolName}, pool); err != nil {
		return nil, nil, fmt.Errorf("reading LocalVolumePool %s: %w", volume.Spec.PoolName, err)
	}

	// The node walk below stays cached, deliberately. What it retrieves is the
	// node agent's published status, already up to one 60s resync old at the
	// source, so reading it live returns the freshest copy of a stale fact.

	// An apiserver failure is an error, not an absence. Folding both together
	// reported "node has not published" for a node that had, and the two want
	// opposite handling: an absence resolves on its own, a transport failure wants
	// controller-runtime's error backoff.
	key := pools.KeyFor(pool)
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes, client.MatchingLabels{key: volume.Spec.NodeID}); err != nil {
		return pool, nil, fmt.Errorf("listing nodes labelled %s=%s: %w", key, volume.Spec.NodeID, err)
	}
	if len(nodes.Items) != 1 {
		// Zero: the node is gone. More than one: a split-brain identity collision.
		// Neither is an apiserver failure, so both stay absences.
		return pool, nil, nil
	}

	var observed v1alpha1.LocalVolumeNode
	switch err := r.Client.Get(ctx, client.ObjectKey{Name: nodes.Items[0].Name}, &observed); {
	case apierrors.IsNotFound(err):
		// The node agent has never created its LocalVolumeNode — the purest form of
		// "has not published yet", and an absence rather than an error.
		return pool, nil, nil
	case err != nil:
		return pool, nil, fmt.Errorf("reading LocalVolumeNode %s: %w", nodes.Items[0].Name, err)
	}

	for i := range observed.Status.Pools {
		if observed.Status.Pools[i].Name == volume.Spec.PoolName {
			return pool, &observed.Status.Pools[i], nil
		}
	}
	return pool, nil, nil
}

// reconcilePVC resolves the PVC, confirms it is Bound and its StorageClass allows
// expansion, and merge-patches its request. refused is true when the whole
// transition was refused and Reconcile must stop without writing anything else.
func (r *Reconciler) reconcilePVC(
	ctx context.Context, volume *v1alpha1.LocalVolume, targetBytes int64,
) (refused bool, requeueAfter time.Duration, err error) {
	claim := volume.Spec.Claim
	pvcKey := client.ObjectKey{Namespace: claim.Namespace, Name: claim.Name}

	// Live, not cached: managerOptions puts PersistentVolumeClaim in
	// Client.Cache.DisableFor precisely so this Get bypasses the cache instead of
	// starting a cluster-wide PVC informer.
	var pvc corev1.PersistentVolumeClaim
	switch err := r.Client.Get(ctx, pvcKey, &pvc); {
	case apierrors.IsNotFound(err):
		// The PVC is gone, so there is nothing left to keep honest. Proceed as for a
		// nil claim rather than refusing to grow a volume whose usage is real.
		return false, 0, nil
	case err != nil:
		return false, 0, fmt.Errorf("reading PersistentVolumeClaim %s: %w", pvcKey, err)
	}

	// Checked as a precondition, before resolving the StorageClass: the apiserver
	// refuses any request change on an unbound claim with a bare Forbidden, which
	// controller-runtime would then retry forever with no event and no named
	// remedy. The patch error path below is untouched and still propagates.
	if pvc.Status.Phase != corev1.ClaimBound {
		r.Recorder.Event(volume, corev1.EventTypeWarning, reasonPVCNotBound, fmt.Sprintf(
			"cannot grow volume %s yet: PersistentVolumeClaim %s/%s is not Bound (phase %q); "+
				"GrowToActual will retry once it binds. The %s label is left in place",
			volume.Name, pvc.Namespace, pvc.Name, pvc.Status.Phase, enforcement.Label))
		// Binding is the PV controller's work and it writes the PVC, not this
		// LocalVolume, so nothing about the bind re-enters this reconciler. Unlike
		// the refusals that name a human remedy, this one resolves on its own.
		return true, r.resyncPeriod(), nil
	}

	className := ""
	if pvc.Spec.StorageClassName != nil {
		className = *pvc.Spec.StorageClassName
	}

	allowed := false
	if className != "" {
		var sc storagev1.StorageClass
		switch err := r.Client.Get(ctx, client.ObjectKey{Name: className}, &sc); {
		case err == nil:
			// StorageClass carries AllowVolumeExpansion directly, not
			// under.Spec -- unlike most Kubernetes objects, it has no
			// spec/status split at all.
			allowed = sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion
		case apierrors.IsNotFound(err):
			allowed = false
		default:
			return false, 0, fmt.Errorf("reading StorageClass %s: %w", className, err)
		}
	}

	if !allowed {
		// Change nothing at all — not the PVC, not the volume spec — and leave the
		// label in place, so the operator's remedy needs no re-labelling.
		remedy := fmt.Sprintf("kubectl patch storageclass %s -p '{\"allowVolumeExpansion\":true}'", className)
		if className == "" {
			remedy = fmt.Sprintf(
				"set a storageClassName on PersistentVolumeClaim %s/%s naming a class with "+
					"allowVolumeExpansion: true", pvc.Namespace, pvc.Name)
		}
		r.Recorder.Event(volume, corev1.EventTypeWarning, reasonStorageClassNotExpandable, fmt.Sprintf(
			"cannot grow volume %s to cover its observed usage: PersistentVolumeClaim %s/%s's "+
				"StorageClass %q does not allow expansion (the apiserver "+
				"refuses the PVC patch with \"only dynamically provisioned pvc can be resized and the "+
				"storageclass that provisions the pvc must support resize\"). Run `%s` and retry; the "+
				"%s label is left in place, so no re-labelling is needed",
			volume.Name, pvc.Namespace, pvc.Name, className, remedy, enforcement.Label))
		// Timed: the remedy patches the StorageClass, an object this reconciler does
		// not watch, and an idle volume emits no event of its own. The Warning
		// re-firing once per resync is the accepted price of a remedy that resolves.
		return true, r.resyncPeriod(), nil
	}

	// A merge patch, not a read-modify-write Update: an Update would write back
	// every field this read happened to see and could clobber a concurrent tenant
	// edit. This is the `persistentvolumeclaims: patch` verb in controller-rbac.yaml.
	original := pvc.DeepCopy()
	if pvc.Spec.Resources.Requests == nil {
		pvc.Spec.Resources.Requests = corev1.ResourceList{}
	}
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = *resource.NewQuantity(targetBytes, resource.BinarySI)
	if err := r.Client.Patch(ctx, &pvc, client.MergeFrom(original)); err != nil {
		return false, 0, fmt.Errorf("patching PersistentVolumeClaim %s: %w", pvcKey, err)
	}
	return false, 0, nil
}

// clearLabel removes the enforcement label with no other write.
func (r *Reconciler) clearLabel(ctx context.Context, volume *v1alpha1.LocalVolume) error {
	if _, present := volume.Labels[enforcement.Label]; !present {
		return nil
	}
	delete(volume.Labels, enforcement.Label)
	if err := r.Client.Update(ctx, volume); err != nil {
		return fmt.Errorf("clearing the %s label from volume %s: %w", enforcement.Label, volume.Name, err)
	}
	return nil
}

// poolOvercommitted asks whether the DELTA between the old and newly-grown
// reservation exceeds what the volume's node reports as allocatable for the pool.
// pool and nodeStatus are growInodeRatio's pre-fetched values; either being nil
// makes this do its own walk.
func (r *Reconciler) poolOvercommitted(
	ctx context.Context, volume *v1alpha1.LocalVolume, oldRequestedBytes int64,
	pool *v1alpha1.LocalVolumePool, nodeStatus *v1alpha1.PoolStatus,
) bool {
	if pool == nil || nodeStatus == nil {
		var err error
		// pool is not consulted below; only nodeStatus is.
		_, nodeStatus, err = r.poolAndNodeStatus(ctx, volume)
		if err != nil || nodeStatus == nil {
			return false
		}
	}

	// A reservation DELTA, not the whole new reservation: the existing reservation
	// is already counted in the node's AllocatedBytes, exactly as
	// ControllerExpandVolume computes it.
	delta := v1alpha1.ReservationFor(volume.Spec.RequestedBytes, volume.Spec.OvercommitPercent) -
		v1alpha1.ReservationFor(oldRequestedBytes, volume.Spec.OvercommitPercent)
	return nodeStatus.AllocatableBytes < delta
}

// GrowHeadroomBytes rounds usedBytes up to the next GiB and adds one FURTHER GiB
// of margin. Rounding alone is wrong at the boundary this exists to cover: usage
// already on a GiB multiple rounds to itself, and growing the request to exactly
// what is on disk leaves the very next write ENOSPC.
func GrowHeadroomBytes(usedBytes int64) int64 {
	return ceilToUnit(usedBytes, byteMarginUnit) + byteMarginUnit
}

// GrowHeadroomInodes is GrowHeadroomBytes' inode-axis twin at a smaller unit:
// 1024 inodes is generous headroom without inflating the derived rating.
func GrowHeadroomInodes(usedInodes int64) int64 {
	return ceilToUnit(usedInodes, inodeMarginUnit) + inodeMarginUnit
}

func ceilToUnit(value, unit int64) int64 {
	if value < 0 {
		value = 0
	}
	return ((value + unit - 1) / unit) * unit
}

// RequiredInodeRatio returns an upper bound on the inodeLimitPerGiB needed for
// quota.DeriveInodeLimit(requestedBytes, ratio, minimum) >= targetInodes to hold,
// for every minimum a pool could configure. It can exceed the true minimum by
// one when requestedBytes is not a whole number of GiB; over-estimating is the
// safe direction for both consumers.
func RequiredInodeRatio(requestedBytes, targetInodes int64) int64 {
	if requestedBytes <= 0 || targetInodes <= 0 {
		return 0
	}
	return ceilMulDiv(uint64(targetInodes), bytesPerGiB, uint64(requestedBytes))
}

// InForceInodeRatio returns the inodeLimitPerGiB ratio exactly in force for this
// volume right now, mirroring internal/node/agent/capacity.go's volumeInodeRatio,
// and whether that answer is trustworthy at all.
func InForceInodeRatio(
	volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool, nodeStatus *v1alpha1.PoolStatus,
) (ratio int64, exact bool) {
	if volume.Spec.InodeLimitPerGiB > 0 {
		ratio = volume.Spec.InodeLimitPerGiB
		if max := pool.Spec.MaxInodeLimitPerGiB; max > 0 && ratio > max {
			ratio = max
		}
		return ratio, true
	}

	// effectiveInodeRatio's own maxPerGiB: the pool's max, with the derivation
	// ceiling substituted when it is unset.
	maxPerGiB := pool.Spec.MaxInodeLimitPerGiB
	if maxPerGiB <= 0 {
		maxPerGiB = inodeRatioCeiling
	}

	if ratio = pool.Spec.InodeLimitPerGiB; ratio > 0 {
		if ratio > maxPerGiB {
			ratio = maxPerGiB
		}
		return ratio, true
	}

	if nodeStatus == nil || nodeStatus.TotalBytes <= 0 || nodeStatus.InodesTotal <= 0 {
		return 0, false
	}

	// effectiveInodeRatio clamps maxPerGiB against the ceiling BEFORE handing it to
	// the derivation, so the ceiling applies whatever maxInodeLimitPerGiB says.
	ceiling := maxPerGiB
	if ceiling > inodeRatioCeiling {
		ceiling = inodeRatioCeiling
	}
	return derivedInodeRatio(nodeStatus.TotalBytes, nodeStatus.InodesTotal, ceiling), true
}

// derivedInodeRatio transcribes quota.DeriveInodeLimitPerGiB, restated rather than
// imported so this package does not link that one's kernel-facing seam.
// TestDerivedInodeRatioMatchesTheRealFormula is what keeps the two in step.
func derivedInodeRatio(totalBytes, totalInodes, maxPerGiB int64) int64 {
	sizeGiB := totalBytes / int64(bytesPerGiB)
	if sizeGiB <= 0 {
		sizeGiB = 1
	}
	ratio := totalInodes / 2 / sizeGiB
	if maxPerGiB > 0 && ratio > maxPerGiB {
		ratio = maxPerGiB
	}
	if ratio <= 0 {
		// Zero means UNLIMITED to the kernel, which is the escape hatch mandatory
		// inode limits exist to close.
		ratio = 1
	}
	return ratio
}

// ProjectedInodeRating is what quota.DeriveInodeLimit would derive at targetBytes
// under ratio, ignoring the minimum floor — which can only raise the real result,
// so ignoring it only ever makes growInodeRatio decide an override is needed when
// it was not. It is exact, not an estimate, whenever ratio is
// InForceInodeRatio's own exact answer: both compute the identical 128-bit
// ceiling, so there is no rounding gap.
func ProjectedInodeRating(ratio, targetBytes int64) int64 {
	if ratio <= 0 || targetBytes <= 0 {
		return 0
	}
	return ceilMulDiv(uint64(ratio), uint64(targetBytes), bytesPerGiB)
}

// ceilMulDiv computes ceil(a*b/c) using a 128-bit intermediate product, clamped
// to math.MaxInt64. Shared by RequiredInodeRatio and ProjectedInodeRating.
func ceilMulDiv(a, b, c uint64) int64 {
	if c == 0 {
		return math.MaxInt64
	}
	hi, lo := bits.Mul64(a, b)
	if hi >= c {
		// The exact result does not fit in 64 bits. Unreachable at any realistic
		// scale, guarded rather than left to bits.Div64's documented panic.
		return math.MaxInt64
	}
	quo, rem := bits.Div64(hi, lo, c)
	if rem != 0 {
		quo++
	}
	if quo > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(quo)
}

// hasEnforcementLabel is the predicate SetupWithManager registers.
func hasEnforcementLabel() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		_, present := obj.GetLabels()[enforcement.Label]
		return present
	})
}

// SetupWithManager registers the reconciler, predicated on the enforcement label.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("enforcement-grow").
		For(&v1alpha1.LocalVolume{}, builder.WithPredicates(hasEnforcementLabel())).
		Complete(r)
}
