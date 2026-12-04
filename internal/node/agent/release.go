// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// release performs the node half of DeleteVolume: remove the directory unless it
// turns out to be another volume's, release the project ID, then clear the finalizer
// so the object can go.
// For a legacy-GC cleanup record it reports completion on the
// record instead and leaves the finalizer for legacy GC.
func (r *VolumeReconciler) release(
	ctx context.Context, volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool,
) (reconcile.Result, error) {
	logger := log.FromContext(ctx).WithValues("volume", volume.Name)

	if !controllerutil.ContainsFinalizer(volume, FinalizerNodeCleanup) {
		// Four removers, all legitimate: an earlier pass of this same
		// path; an admin clearing it by hand — which the runbook
		// documents as the escape for the permanent case; the reaper, on
		// an ORDINARY volume under orphanPolicy Delete, after the grace,
		// on a record already carrying a deletion timestamp; and legacy GC,
		// on a CLEANUP record, after releasedAt was
		// reported and the stranded PV deleted.
		return reconcile.Result{}, nil
	}

	// A cleanup record whose signal is already written: teardown is
	// recorded done and legacy GC owns the rest. Nothing
	// on disk or on the object is touched again.
	if volume.Spec.LegacyCleanup && volume.Status.ReleasedAt != nil {
		return reconcile.Result{}, nil
	}

	if volume.Status.Phase != v1alpha1.VolumePhaseReleasing {
		volume.Status.Phase = v1alpha1.VolumePhaseReleasing
		if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, ReasonReleasing,
			"removing the volume directory and releasing the project ID"); err != nil {
			return reconcile.Result{}, err
		}
	}

	// Without the pool we do not know where.meta lives, so the
	// descriptor cannot be marked Releasing and cleanup cannot be
	// completed. Deletion blocks rather than reporting silent success —
	// deliberately, in contrast to upstream.
	if pool == nil {
		return r.releaseFault(ctx, volume, ReasonPoolNotFound, fmt.Sprintf(
			"cannot release %s: pool %q is not assigned to this node, so its "+
				"descriptor directory is unknown; deletion is blocked rather than "+
				"silently succeeding", volume.Name, volume.Spec.PoolName))
	}

	// The pool-usable gate, the same one provision runs, and it belongs
	// here for a reason Teardown cannot supply itself. Every step of
	// teardown tolerates an absent artefact by design — MarkReleasing
	// swallows ENOENT for a wiped-pool node, RemoveVolumeDir and
	// RemoveDescriptor are absent-tolerant by contract — so on a pool
	// whose filesystem is not mounted, but whose mount point still exists
	// as a plain directory, all three succeed vacuously.
	if _, err := r.PoolFS.Inspect(r.hostPath(pool.Spec.Path)); err != nil {
		return r.releaseFault(ctx, volume, ReasonFilesystemError, fmt.Sprintf(
			"cannot release %s: pool %q at %s is unusable (%s): %v; deletion is "+
				"blocked rather than reporting a cleanup that never reached the data",
			volume.Name, pool.Name, pool.Spec.Path, ReasonForError(err), err))
	}

	// Whose directory it is, asked of the kernel for the reason provision asks: two
	// records can name one directory, and this one may be the record that was refused.
	foreign, err := r.foreignStamp(ctx, volume)
	if err != nil {
		return r.releaseFault(ctx, volume, ReasonFilesystemError, fmt.Sprintf(
			"cannot release %s: establishing whose directory %s is: %v; deletion is blocked "+
				"rather than erasing what may be another volume's data",
			volume.Name, volume.Spec.Path, err))
	}
	if foreign != 0 {
		// Released WITHOUT the directory rather than blocked: deleting the record is the
		// way out of phase Failed, and nothing would ever change the answer above. The
		// event is the only trace, since the object it is recorded on is about to go.
		r.Recorder.Event(volume, corev1.EventTypeWarning, ReasonDirectoryKept, fmt.Sprintf(
			"%s is left in place: it carries project ID %d, not this volume's (%d), so its "+
				"contents are not this volume's to erase. If no other volume uses it, remove it "+
				"on the node by hand",
			volume.Spec.Path, foreign, volume.Status.ProjectID))
		logger.Info("releasing the volume without its directory, which carries a foreign project ID",
			"path", volume.Spec.Path, "projectID", volume.Status.ProjectID, "foreignProjectID", foreign)
		if err := volumefs.RemoveDescriptor(r.hostPath(pool.Spec.Path), volume.Name); err != nil {
			return r.releaseFault(ctx, volume, ReasonFilesystemError,
				fmt.Sprintf("removing the descriptor of %s: %v", volume.Name, err))
		}
	} else if err := volumefs.Teardown(
		// Teardown encodes the ordering — mark the descriptor
		// Releasing, remove the directory, remove the descriptor. Calling the
		// three parts here in any other order produces the one on-disk state
		// that must never be auto-cleaned.
		r.hostPath(pool.Spec.Path), volume.Name, r.hostPath(volume.Spec.Path),
	); err != nil {
		return r.releaseFault(ctx, volume, ReasonFilesystemError,
			fmt.Sprintf("tearing down %s: %v", volume.Name, err))
	}

	// Clear the kernel's limits before the ID becomes reusable. Nothing
	// depends on it — the next volume to receive this ID applies its own
	// limits unconditionally — but a phantom limit attached to
	// a free project ID is the kind of state that makes a later debugging
	// session much harder than it needs to be.
	if volume.Status.ProjectID != 0 {
		if err := r.FS.ApplyLimits(r.hostPath(pool.Spec.Path), volume.Status.ProjectID, 0, 0); err != nil {
			return r.releaseFault(ctx, volume, ReasonFilesystemError,
				fmt.Sprintf("clearing limits for project %d: %v",
					volume.Status.ProjectID, err))
		}
	}

	// A legacy-GC cleanup record REPORTS and stops; the controller's legacy
	// GC will remove its finalizer after deleting the stranded
	// PersistentVolume. The signal has to be
	// observable AFTER this node is done and BEFORE the record
	// disappears, which rules out removing the finalizer here: a
	// watch's delete event carries no state into a reconcile request.
	if volume.Spec.LegacyCleanup {
		now := metav1.Now()
		volume.Status.ReleasedAt = &now
		directory := "the legacy directory is gone"
		if foreign != 0 {
			directory = fmt.Sprintf("the directory was left in place, because it carries project ID "+
				"%d of another LocalVolume on this node", foreign)
		}
		if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, ReasonReleased, directory+
			"; awaiting the controller's legacy GC to delete the stranded PersistentVolume and "+
			"remove this record's finalizer"); err != nil {
			return reconcile.Result{}, err
		}
		logger.Info("cleanup record released; awaiting legacy GC")
		return reconcile.Result{}, nil
	}

	// Last, and only once everything above succeeded. The ID is released
	// by the CR disappearing: nothing re-derives allocations by scanning
	// the filesystem.
	controllerutil.RemoveFinalizer(volume, FinalizerNodeCleanup)
	if err := r.Client.Update(ctx, volume); err != nil {
		return reconcile.Result{}, fmt.Errorf(
			"removing the cleanup finalizer from %s: %w", volume.Name, err)
	}

	logger.Info("volume released", "projectID", volume.Status.ProjectID)
	return reconcile.Result{}, nil
}

// foreignStamp returns the project ID on the volume's directory when that ID marks
// the directory as another's, and 0 when the directory is this volume's to erase or
// is not there.
//
// An ordinary volume stamps its directory with its own ID before anything is stored
// in it, so any other ID is foreign, whoever it belongs to. A cleanup record holds no
// ID and its directory was never adopted: an ID on it is foreign only if a LocalVolume
// on this node holds it, because a local-path-provisioner setup script that applies
// XFS quotas stamps the directories it creates. IDs are compared within the node,
// where they are unique.
func (r *VolumeReconciler) foreignStamp(ctx context.Context, volume *v1alpha1.LocalVolume) (uint32, error) {
	path := r.hostPath(volume.Spec.Path)
	info, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		return 0, nil
	case err != nil:
		return 0, err
	case !info.IsDir():
		// Removing it unlinks this one name and follows nothing.
		return 0, nil
	}

	actual, err := r.FS.VerifyStamp(path)
	if err != nil {
		return 0, err
	}
	if actual == 0 || actual == volume.Status.ProjectID {
		return 0, nil
	}
	if !volume.Spec.LegacyCleanup {
		return actual, nil
	}

	var volumes v1alpha1.LocalVolumeList
	if err := r.APIReader.List(ctx, &volumes); err != nil {
		return 0, fmt.Errorf("listing volumes to find the holder of project ID %d: %w", actual, err)
	}
	if usedProjectIDs(volumes.Items, volume.Spec.NodeID, volume.Name)[actual] {
		return actual, nil
	}
	return 0, nil
}

// releaseFault reports a problem that blocks deletion.
func (r *VolumeReconciler) releaseFault(
	ctx context.Context, volume *v1alpha1.LocalVolume, reason, message string,
) (reconcile.Result, error) {
	retry := r.faultRetry(volume, reason)
	if err := r.writeStatus(ctx, volume, metav1.ConditionFalse, reason, message); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: retry}, nil
}
