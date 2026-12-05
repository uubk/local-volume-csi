// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
	"github.com/uubk/local-volume-csi/internal/policy/display"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// StampSliceRequeue is how long a Stamping volume waits before its next slice.
// Explicit rather than reconcile.Result{Requeue: true} — see the requeue site at
// the tail of provision for why that spelling is harmful here.
const StampSliceRequeue = 100 * time.Millisecond

// DefaultStampInodesPerSecond is the walk throttle used when a pool's
// spec.adoption is nil, matching AdoptionPolicy.StampInodesPerSecond's CRD
// default. A default inside an absent optional struct never fires at the
// apiserver, so this constant is what actually reaches such a pool.
const DefaultStampInodesPerSecond = 1000

// DefaultStampBudget is what a pool with no adoption block gets. It must match
// AdoptionPolicy.StampBudgetSeconds' CRD default, which covers the other case.
const DefaultStampBudget = 5 * time.Second

// maxStampBudgetSeconds mirrors AdoptionPolicy.StampBudgetSeconds' CRD maximum,
// so stampStalled's message can name the ceiling rather than advise raising a
// budget the apiserver would refuse.
const maxStampBudgetSeconds = 30

// provision drives a volume from Pending to Ready.
func (r *VolumeReconciler) provision(
	ctx context.Context, volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool,
) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("volume", volume.Name, "pool", pool.Name)

	// Inspect first: the inode rating derives from this filesystem's
	// f_files, and effectiveInodeRatio dereferences the facts.
	facts, err := r.PoolFS.Inspect(r.hostPath(pool.Spec.Path))
	if err != nil {
		// ReasonFilesystemError rather than ReasonForError(err): that helper returns
		// the NODE's vocabulary, none of which is in the LocalVolume condition table.
		// The underlying reason still travels in the message.
		return r.fault(ctx, volume, ReasonFilesystemError, fmt.Sprintf(
			"pool %q at %s is unusable (%s): %v",
			pool.Name, pool.Spec.Path, ReasonForError(err), err))
	}

	// The rating: what this volume is held to, published whether or not it is
	// currently enforced. Never divided by overcommit, since inode consumption has
	// no sparse-usage pattern to exploit.
	inodeLimit := int64(quota.DeriveInodeLimit(
		uint64(volume.Spec.RequestedBytes),
		uint64(volumeInodeRatio(*pool, volume, facts)),
		uint64(pool.Spec.MinInodesPerVolume),
	))

	if volume.Status.ProjectID == 0 {
		id, err := r.nextProjectID(ctx, volume, pool)
		switch {
		case errors.Is(err, errProjectIDRangeExhausted):
			return r.fault(ctx, volume, ReasonProjectIDRangeExhausted, err.Error())
		case errors.Is(err, errProjectIDUnknown):
			return r.fault(ctx, volume, ReasonFilesystemError, err.Error())
		case err != nil:
			return reconcile.Result{}, err
		}

		// Written to status BEFORE anything on the filesystem is touched. A crash
		// between this write and the stamp is recoverable; the reverse is not, since
		// a directory stamped with an ID that exists nowhere in etcd is invisible to
		// every future allocation and eventually handed out twice.
		volume.Status.ProjectID = id
		volume.Status.Phase = v1alpha1.VolumePhasePending
		if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, ReasonPending,
			fmt.Sprintf("allocated project ID %d; provisioning", id)); err != nil {
			return reconcile.Result{}, err
		}
	}

	// A provisioned volume whose directory is gone means the data is gone.
	// Recreating it would present an empty volume to a workload that expects its
	// data, so this reports and stops rather than making the discrepancy disappear.
	// The phase cannot decide it: fault moves any volume back to Pending.
	exists, err := volumefs.VolumeDirExists(r.hostPath(volume.Spec.Path))
	if err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("checking %s: %v", volume.Spec.Path, err))
	}
	adopted := volume.Spec.Provenance == v1alpha1.ProvenanceAdopted
	if !exists && (provisionedBefore(volume) || adopted) {
		why := "this volume was provisioned before"
		if volume.Status.RetainedAt != nil {
			why = "this volume was Retained — its claim was released under reclaimPolicy " +
				"Retain and its data was deliberately kept"
		}
		if volume.Status.OrphanedAt != nil || volume.Status.Phase == v1alpha1.VolumePhaseOrphaned {
			why = "this volume was Orphaned — its node object vanished and this node now " +
				"presents the same identity, but the directory this node should hold is not " +
				"here (the recreated-clean case)"
		}
		if adopted {
			why = "this volume was adopted from an existing tree, so the directory IS its " +
				"data — check whether the legacy provisioner removed it, which it does for " +
				"any PV whose reclaimPolicy is not Retain"
		}
		return r.fail(ctx, volume, ReasonVolumeDataMissing, fmt.Sprintf(
			"volume directory %s does not exist, but %s; the data is gone and will not be "+
				"silently recreated", volume.Spec.Path, why))
	}

	// Created only when it is not already there. CreateVolumeDir also chmods to
	// 0777, and on the collision path below the directory belongs to another
	// allocator, so widening its mode before establishing whose it is would be a
	// silent overwrite. The mode is asserted after the check instead.
	if !exists {
		if err := volumefs.CreateVolumeDir(r.hostPath(volume.Spec.Path)); err != nil {
			return r.fault(ctx, volume, ReasonFilesystemError, err.Error())
		}
	}

	// Ask the kernel what is actually on the directory rather than trusting status.
	// Project IDs are a global namespace per filesystem and containerd and kubelet
	// allocate from it too, so a disagreement means someone else owns this project
	// and stamping over it would silently replace their limit.
	actual, err := r.FS.VerifyStamp(r.hostPath(volume.Spec.Path))
	if err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("reading the project ID on %s: %v", volume.Spec.Path, err))
	}
	if actual != 0 && actual != volume.Status.ProjectID {
		return r.fail(ctx, volume, ReasonProjectIDCollision, fmt.Sprintf(
			"%s carries project ID %d but this volume was allocated %d; "+
				"refusing to overwrite another allocator's project",
			volume.Spec.Path, actual, volume.Status.ProjectID))
	}

	// The directory is ours, so its mode is ours to assert. Unconditional rather
	// than scoped to the pre-existing case: os.Mkdir's mode is masked by the umask,
	// so even a directory just created is not reliably 0777 until something chmods.
	if err := volumefs.CreateVolumeDir(r.hostPath(volume.Spec.Path)); err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError, err.Error())
	}

	// Zero is what the kernel reports for a directory that was never stamped, and
	// re-stamping an already-correct one is a no-op, so both cases take this path.
	if err := r.FS.Stamp(r.hostPath(volume.Spec.Path), volume.Status.ProjectID); err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("stamping %s with project %d: %v",
				volume.Spec.Path, volume.Status.ProjectID, err))
	}

	// The adoption walk. Stamp above set PROJINHERIT, which covers every entry
	// created from now on; this covers what was already there. Native volumes never
	// enter it, since a directory this reconcile just created has no contents.
	stampComplete := true
	if volume.Spec.Provenance == v1alpha1.ProvenanceAdopted &&
		volume.Status.StampCompletedAt == nil {
		// Captured before the call, because the cursor in status is overwritten
		// below and the stall check needs the value the walk was actually given.
		resumeFrom := volume.Status.StampCursor
		budget := stampBudget(pool)

		walkCtx, cancel := context.WithTimeout(ctx, budget)
		progress, err := r.FS.StampTree(walkCtx, r.hostPath(volume.Spec.Path), volume.Status.ProjectID,
			StampOptions{
				InodesPerSecond: stampRate(pool),
				ResumeAfterPath: resumeFrom,
			})
		cancel()

		// Checked BEFORE err, because walkCtx is cancelled by two events StampTree
		// reports identically — its own deadline (the budget expiring, normal) and
		// the parent being cancelled (the manager shutting down). Carrying on from
		// the latter would do filesystem work no writeStatus could ever persist.
		if ctx.Err() != nil {
			return reconcile.Result{}, fmt.Errorf(
				"stamping %s was interrupted: %w", volume.Spec.Path, ctx.Err())
		}
		if err != nil {
			return r.fault(ctx, volume, ReasonFilesystemError, fmt.Sprintf(
				"stamping the existing tree under %s: %v", volume.Spec.Path, err))
		}

		// A slice that did not advance the cursor is a STALL, and must never reach
		// the RequeueAfter at the tail of this function. StampTree fast-forwards past
		// every entry at or before the cursor before the throttle applies, so once
		// the tree ahead is large enough that the fast-forward alone exhausts the
		// budget, every later slice does exactly the same thing forever — and that
		// slice's status is byte-identical to the last, so nothing else drives it.
		if !progress.Completed && progress.Cursor == resumeFrom {
			return r.stampStalled(ctx, volume, pool, resumeFrom, progress.InodesVisited, budget)
		}

		// Reset on a fresh walk so the counter means "stamped in the current walk".
		if volume.Status.StampCursor == "" {
			volume.Status.VisitedInodes = 0
		}
		volume.Status.VisitedInodes += int64(progress.InodesStamped)
		volume.Status.StampCursor = progress.Cursor
		stampComplete = progress.Completed

		if stampComplete {
			// Cleared rather than kept: it holds a filename from the tenant's own
			// data and this object is cluster-scoped.
			volume.Status.StampCursor = ""

			// The persisted mark the gate above reads. Set here rather than derived
			// from an empty cursor, which is also the state before the first slice.
			if volume.Status.StampCompletedAt == nil {
				now := metav1.Now()
				volume.Status.StampCompletedAt = &now
			}
		}
	}

	// Applied on every pass, including the Account-mode zeroes: a volume whose
	// quotaMode changes from Enforce to Account must have its kernel limits
	// actually cleared, and only an unconditional call does that.
	var blockLimit, kernelInodeLimit uint64
	if volume.Spec.QuotaMode == v1alpha1.QuotaModeEnforce {
		// bhard is the full request no matter the overcommit factor.
		blockLimit = uint64(volume.Spec.RequestedBytes)
		kernelInodeLimit = uint64(inodeLimit)
	}

	// The enforcement guard, at the only place it can be enforced: the admission
	// webhook runs at failurePolicy: Ignore and was measured to be silently inert.
	// Adopted-and-enforcing only, so the native path takes no extra syscall — a
	// native volume starts empty and cannot be over its request at transition.
	refusal, refusalMessage := enforcement.RefusalNone, ""
	if adopted && volume.Spec.QuotaMode == v1alpha1.QuotaModeEnforce {
		// A second read, before the apply, with the existing one below left in
		// place: applyUsage derives the applied-* status fields from the read-back
		// kernel limits, so moving that call earlier would lag them by a reconcile.
		decision, err := r.FS.ReadUsage(r.hostPath(pool.Spec.Path), volume.Status.ProjectID)
		if err != nil {
			return r.fault(ctx, volume, ReasonFilesystemError, fmt.Sprintf(
				"reading usage for project %d before applying limits: %v",
				volume.Status.ProjectID, err))
		}

		// Already in force means the kernel holds this exact limit right now, so the
		// rule has nothing left to decide — it governs RAISING enforcement, not
		// maintaining it. Without this, the pass after a Force-driven apply would
		// find usage still above the limit and the label already cleared, and would
		// zero what it just applied.
		want := blockLimit
		if bs := facts.BlockBytes; bs > 0 && want > 0 {
			want = ((want + bs - 1) / bs) * bs
		}
		alreadyInForce := decision.BlockLimit == want &&
			decision.InodeLimit == kernelInodeLimit

		if !alreadyInForce {
			verdict := enforcement.Evaluate(
				enforcement.Usage{
					Bytes:  int64(decision.BlockBytes),
					Inodes: int64(decision.InodeCount),
					// The walk's own result, not status.phase: status is what this
					// reconcile is about to write, and the slice above is fresher.
					Complete: stampComplete,
					// The kernel answered, so usage is known by construction — unlike
					// the admission guard, which reads a status that may not exist.
					Known: true,
				},
				enforcement.Limits{Bytes: int64(blockLimit), Inodes: int64(kernelInodeLimit)},
			)

			// Force overrides the USAGE COMPARISON only, never the walk-complete gate.
			// That line is drawn in enforcement.OverridableByForce because the
			// admission guard must draw it identically.
			if !verdict.Allowed() &&
				!(verdict.OverridableByForce() && enforcement.Forced(volume.Labels)) {
				refusal = verdict.Refusal
				refusalMessage = verdict.Message()
				blockLimit, kernelInodeLimit = 0, 0
			}
		}
	}

	if err := r.FS.ApplyLimits(
		r.hostPath(pool.Spec.Path), volume.Status.ProjectID, blockLimit, kernelInodeLimit,
	); err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("applying limits to project %d: %v", volume.Status.ProjectID, err))
	}

	usage, err := r.FS.ReadUsage(r.hostPath(pool.Spec.Path), volume.Status.ProjectID)
	if err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("reading usage for project %d: %v", volume.Status.ProjectID, err))
	}

	// Read back from the directory rather than assumed: this pass may be crossing a
	// volume kubelet published with an fsGroup, and CreateVolumeDir left that mode
	// alone. A constant would misreport exactly the volumes being debugged.
	mode, err := volumefs.ReadVolumeMode(r.hostPath(volume.Spec.Path))
	if err != nil {
		return r.fault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("reading the mode of %s: %v", volume.Spec.Path, err))
	}

	applyUsage(volume, inodeLimit, usage)
	if stampComplete {
		volume.Status.Phase = v1alpha1.VolumePhaseReady
		// The controller MARKS, this agent DERIVES: while internal/controller/retained has set
		// status.retainedAt — an observation only the controller can make, since this
		// agent has no PV access — what would be Ready is Retained. Only Ready:
		// Failed, Stamping, Pending and Releasing keep their own meanings.
		if volume.Status.RetainedAt != nil {
			volume.Status.Phase = v1alpha1.VolumePhaseRetained
		}
	} else {
		// Usage published under Stamping is incomplete by definition and must not
		// drive enforcement decisions. It is published anyway because partial usage
		// plus an honest phase beats no numbers at all for an operator watching a
		// migration, and every consumer already handles it.
		volume.Status.Phase = v1alpha1.VolumePhaseStamping
	}

	// On a full pool the descriptor cannot be rewritten. A volume that was served
	// before has one that still identifies it, and has to stay mountable: the pod
	// that mounts it may be the one that cleans it up. The next pass tries again.
	err = r.syncDescriptor(r.hostPath(pool.Spec.Path), volume, inodeLimit)
	switch {
	case errors.Is(err, syscall.ENOSPC) && provisionedBefore(volume):
		log.FromContext(ctx).Info("the pool is full; leaving the volume's descriptor as it is",
			"volume", volume.Name, "pool", pool.Name, "error", err.Error())
	case err != nil:
		return r.fault(ctx, volume, ReasonFilesystemError, err.Error())
	}

	// Last, once nothing in this pass can fault any more: provisionedBefore reads
	// this field as "the volume was served", and it lands in the same status write
	// as the phase that lets NodePublishVolume mount it.
	volume.Status.AppliedMode = mode

	// writeStatus BEFORE syncLabels. Client.Update decodes the server's response
	// into this same object, and because.status is a subresource the apiserver
	// returns the STORED status — so every field already persisted is reverted in
	// memory, which is why phase would snap back to Pending.
	condStatus, reason, message := metav1.ConditionTrue, ReasonProvisioned,
		fmt.Sprintf("project %d stamped on %s", volume.Status.ProjectID, volume.Spec.Path)
	// Before the !stampComplete branch, so a Stamping volume still reports
	// Stamping: a refusal during the walk is what the walk means. The condition
	// only changes once the walk is done and the refusal is a standing decision.
	if refusal != enforcement.RefusalNone && stampComplete {
		reason = ReasonEnforcementRefused
		message = fmt.Sprintf("quota accounting is live and the limit is NOT applied: %s",
			refusalMessage)
		r.Recorder.Event(volume, corev1.EventTypeWarning, ReasonEnforcementRefused, message)
	}
	if !stampComplete {
		condStatus, reason = metav1.ConditionFalse, ReasonStamping
		message = fmt.Sprintf("stamping the existing tree under %s; %d inodes so far. "+
			"Reported usage is incomplete until this finishes",
			volume.Spec.Path, volume.Status.VisitedInodes)
	}
	if err := r.writeStatus(ctx, volume, condStatus, reason, message); err != nil {
		return reconcile.Result{}, err
	}
	// clearForce is "the limit really went on the kernel this pass": a non-zero
	// blockLimit that no refusal zeroed. An Account-mode or refused volume keeps
	// its Force label, since the override has not been consumed yet.
	if err := r.syncLabels(ctx, volume, blockLimit != 0 && refusal == enforcement.RefusalNone); err != nil {
		return reconcile.Result{}, err
	}

	if !stampComplete {
		// A short explicit delay, not the resync period — and not
		// reconcile.Result{Requeue: true}, which at the pinned controller-runtime
		// re-adds the key rate-limited WITHOUT calling Queue.Forget, so the key's
		// failure count would climb by one per slice up to the 1000s cap.
		return reconcile.Result{RequeueAfter: StampSliceRequeue}, nil
	}

	logger.V(1).Info("volume is ready", "projectID", volume.Status.ProjectID)
	return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
}

// stampStalled reports an adoption walk that cannot advance.
func (r *VolumeReconciler) stampStalled(
	ctx context.Context, volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool,
	resumeFrom string, visited uint64, budget time.Duration,
) (reconcile.Result, error) {
	from := "the start of the tree"
	if resumeFrom != "" {
		from = fmt.Sprintf("cursor %q", resumeFrom)
	}
	message := fmt.Sprintf(
		"the adoption walk under %s made no progress in %s: it traversed %d entries from %s "+
			"and never reached an entry past it, so the resume scan alone consumes the whole "+
			"budget and no later slice can advance either. Reported usage is incomplete and "+
			"must not drive enforcement decisions. This clears itself if the tree "+
			"ahead of the cursor shrinks; otherwise raise "+
			"spec.adoption.stampBudgetSeconds on pool %q, which is currently %s (maximum %ds)",
		volume.Spec.Path, budget, visited, from, pool.Name, budget, maxStampBudgetSeconds)

	r.Recorder.Event(volume, corev1.EventTypeWarning, ReasonStampStalled, message)

	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, ReasonStampStalled, message); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: r.resyncPeriod()}, nil
}

// stampRate is the pool's configured walk throttle. A nil Adoption block resolves
// to the DEFAULT, not to unthrottled: the CRD default never fires when the
// enclosing optional struct is absent, so nil is the common case, and reading it
// as 0 would walk at full speed against a live workload.
func stampRate(pool *v1alpha1.LocalVolumePool) int {
	if pool.Spec.Adoption == nil {
		return DefaultStampInodesPerSecond
	}
	return int(pool.Spec.Adoption.StampInodesPerSecond)
}

// stampBudget is the pool's configured slice budget. A nil Adoption block
// resolves to the DEFAULT for stampRate's reason, and here reading nil as 0 would
// be worse than unthrottled: a zero budget is an already-expired context, so no
// slice ever stamps an entry and every adopted volume on the pool stalls.
func stampBudget(pool *v1alpha1.LocalVolumePool) time.Duration {
	if pool.Spec.Adoption == nil || pool.Spec.Adoption.StampBudgetSeconds <= 0 {
		return DefaultStampBudget
	}
	return time.Duration(pool.Spec.Adoption.StampBudgetSeconds) * time.Second
}

// provisionedBefore reports whether an earlier pass carried this volume all the way
// to a directory a workload could have written to. status.appliedMode is the
// evidence because provision is its only writer, sets it only at the end of a
// successful pass, and nothing ever clears it.
func provisionedBefore(volume *v1alpha1.LocalVolume) bool {
	return volume.Status.AppliedMode != ""
}

// applyUsage fills in the measured half of a volume's status.
func applyUsage(volume *v1alpha1.LocalVolume, inodeLimit int64, usage *VolumeUsage) {
	volume.Status.InodeLimit = inodeLimit
	volume.Status.AppliedQuotaBytes = int64(usage.BlockLimit)
	volume.Status.AppliedInodeLimit = int64(usage.InodeLimit)
	volume.Status.UsedBytes = int64(usage.BlockBytes)
	volume.Status.InodesUsed = int64(usage.InodeCount)

	// What counts against the pool budget is the reservation, never the request or
	// the applied limit. The arithmetic is shared with the controller's admission
	// check because the two numbers get compared.
	volume.Status.ReservationBytes = v1alpha1.ReservationFor(
		volume.Spec.RequestedBytes, volume.Spec.OvercommitPercent)

	volume.Status.ExceedsBlockLimit = volume.Status.UsedBytes > volume.Spec.RequestedBytes
	volume.Status.ExceedsInodeLimit = inodeLimit > 0 && volume.Status.InodesUsed > inodeLimit
	volume.Status.ExceedsRequest = volume.Status.ExceedsBlockLimit || volume.Status.ExceedsInodeLimit

	volume.Status.Display = &v1alpha1.LocalVolumeDisplay{
		Size:   display.Bytes(volume.Spec.RequestedBytes),
		Used:   display.BytesOf(volume.Status.UsedBytes, volume.Spec.RequestedBytes),
		Inodes: display.CountOf(volume.Status.InodesUsed, inodeLimit),
	}
}

// syncDescriptor writes the.meta descriptor, but only when its content would
// change, turning one fsync'd write per volume per resync into one read.
// UpdatedAt is excluded from the comparison, which would otherwise never match.
func (r *VolumeReconciler) syncDescriptor(
	poolRoot string, volume *v1alpha1.LocalVolume, inodeLimit int64,
) error {
	desired := volumefs.Descriptor{
		Version:           volumefs.DescriptorVersion,
		VolumeID:          volume.Name,
		NodeID:            volume.Spec.NodeID,
		Pool:              volume.Spec.PoolName,
		Path:              volume.Spec.Path,
		RequestedBytes:    volume.Spec.RequestedBytes,
		InodeLimit:        inodeLimit,
		ProjectID:         volume.Status.ProjectID,
		Provenance:        string(volume.Spec.Provenance),
		Phase:             string(volume.Status.Phase),
		QuotaMode:         string(volume.Spec.QuotaMode),
		OvercommitPercent: volume.Spec.OvercommitPercent,

		// Supplied by the CSI controller, which is the first thing that knows it;
		// nil when nothing set one, which is honest about what the writer knew.
		Claim: descriptorClaim(volume),
	}

	if current, err := volumefs.ReadDescriptor(poolRoot, volume.Name); err == nil {
		if sameDescriptor(*current, desired) {
			return nil
		}
	}
	return volumefs.WriteDescriptor(poolRoot, desired)
}

// sameDescriptor compares everything a reader would act on, ignoring the
// timestamp.
func sameDescriptor(a, b volumefs.Descriptor) bool {
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}

// syncLabels reconciles the two labels provision owns, in one Update.
func (r *VolumeReconciler) syncLabels(
	ctx context.Context, volume *v1alpha1.LocalVolume, clearForce bool,
) error {
	exceedsDiffers := exceedsLabelStale(volume)
	forceDiffers := clearForce && enforcement.Forced(volume.Labels)

	if !exceedsDiffers && !forceDiffers {
		return nil
	}

	if volume.Status.ExceedsRequest {
		if volume.Labels == nil {
			volume.Labels = map[string]string{}
		}
		volume.Labels[LabelExceedsRequest] = exceedsRequestValue
	} else {
		delete(volume.Labels, LabelExceedsRequest)
	}
	if forceDiffers {
		delete(volume.Labels, enforcement.Label)
	}

	if err := r.Client.Update(ctx, volume); err != nil {
		return fmt.Errorf("updating the labels on %s: %w", volume.Name, err)
	}
	return nil
}
