// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// errProjectIDRangeExhausted means the pool's projectIDRange holds no free
// ID. It is not a terminal failure: deleting a volume on this node or a
// leftover directory frees one, so the caller keeps the volume Pending and
// retries.
var errProjectIDRangeExhausted = errors.New("projectIDRange exhausted")

// errProjectIDUnknown means the filesystem could not say whether a project ID
// is in use. Nothing is allocated on a guess.
var errProjectIDUnknown = errors.New("cannot tell which project IDs are in use")

// nextProjectID picks an ID for a volume that does not yet have one.
//
// LocalVolumes are the record of what this driver allocated, and the kernel is
// the record of what is on the disk. They differ once a directory outlives its
// LocalVolume, so a candidate has to be free in both.
func (r *VolumeReconciler) nextProjectID(
	ctx context.Context, volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool,
) (uint32, error) {
	var volumes v1alpha1.LocalVolumeList
	if err := r.APIReader.List(ctx, &volumes); err != nil {
		return 0, fmt.Errorf("listing volumes to collect used project IDs: %w", err)
	}
	used := usedProjectIDs(volumes.Items, volume.Spec.NodeID, volume.Name)

	// The volume's own directory may already be stamped: it was restored
	// without its status, or adopted from an earlier installation. The files
	// the kernel counts under that ID are then this volume's, and any other
	// ID would fail against the stamp as a collision.
	carried, err := r.carriedProjectID(volume)
	if err != nil {
		return 0, err
	}
	if carried != 0 && !used[carried] &&
		carried >= pool.Spec.ProjectIDRange.Start && carried <= pool.Spec.ProjectIDRange.End {
		return carried, nil
	}

	id, skipped, err := allocateProjectID(used, pool.Spec.ProjectIDRange, func(id uint32) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		return r.projectHoldsFiles(pool, id)
	})
	if err == nil && skipped > 0 {
		log.FromContext(ctx).Info("skipped project IDs held by files no LocalVolume on this node describes",
			"pool", pool.Name, "skipped", skipped, "allocated", id)
	}
	return id, err
}

// carriedProjectID reads the project ID on the volume's directory, or 0 when
// there is no directory or no stamp.
func (r *VolumeReconciler) carriedProjectID(volume *v1alpha1.LocalVolume) (uint32, error) {
	dir := r.hostPath(volume.Spec.Path)
	exists, err := volumefs.VolumeDirExists(dir)
	if err != nil {
		return 0, fmt.Errorf("%w: checking %s: %w", errProjectIDUnknown, volume.Spec.Path, err)
	}
	if !exists {
		return 0, nil
	}
	id, err := r.FS.VerifyStamp(dir)
	if err != nil {
		return 0, fmt.Errorf("%w: reading the project ID on %s: %w", errProjectIDUnknown, volume.Spec.Path, err)
	}
	return id, nil
}

// projectHoldsFiles reports whether the kernel charges anything to a project.
// Even an empty directory counts as one inode. Limits alone do not count: they
// are what an interrupted release leaves behind, and the next volume to get the
// ID replaces them.
func (r *VolumeReconciler) projectHoldsFiles(pool *v1alpha1.LocalVolumePool, id uint32) (bool, error) {
	usage, err := r.FS.ReadUsage(r.hostPath(pool.Spec.Path), id)
	switch {
	case errors.Is(err, quota.ErrNoQuotaRecord):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("%w: %w", errProjectIDUnknown, err)
	}
	return usage.InodeCount > 0 || usage.BlockBytes > 0, nil
}

// usedProjectIDs collects every project ID already committed to a
// LocalVolume on this node.
func usedProjectIDs(volumes []v1alpha1.LocalVolume, nodeID, exclude string) map[uint32]bool {
	used := make(map[uint32]bool, len(volumes))
	for _, volume := range volumes {
		if volume.Spec.NodeID != nodeID || volume.Name == exclude {
			continue
		}
		if volume.Status.ProjectID != 0 {
			used[volume.Status.ProjectID] = true
		}
	}
	return used
}

// allocateProjectID returns the lowest ID in the range that no volume on this
// node holds and that holdsFiles clears, and how many it skipped on
// holdsFiles' word.
//
// holdsFiles is asked only about IDs no volume holds, up to the first free one,
// so an allocation costs one quota lookup plus one per leftover ID before it.
func allocateProjectID(
	used map[uint32]bool, r v1alpha1.ProjectIDRange, holdsFiles func(uint32) (bool, error),
) (id uint32, skipped uint64, err error) {
	start := uint64(r.Start)
	if start == 0 {
		// Project 0 is XFS's "no project". The CRD sets Minimum=1; this
		// covers a range that predates it or arrives from a test.
		start = 1
	}
	end := uint64(r.End)

	for id := start; id <= end; id++ {
		if used[uint32(id)] {
			continue
		}
		held, err := holdsFiles(uint32(id))
		if err != nil {
			return 0, skipped, err
		}
		if !held {
			return uint32(id), skipped, nil
		}
		skipped++
	}

	var size uint64
	if end >= start {
		size = end - start + 1
	}
	if skipped == 0 {
		return 0, 0, fmt.Errorf("%w: all %d IDs in %d-%d are held by LocalVolumes on this node",
			errProjectIDRangeExhausted, size, r.Start, r.End)
	}
	return 0, skipped, fmt.Errorf("%w: none of the %d IDs in %d-%d is free: %d held by LocalVolumes on "+
		"this node, %d held by files no LocalVolume on this node describes. Deleting volumes frees only the "+
		"former; remove the leftover directories or widen the range",
		errProjectIDRangeExhausted, size, r.Start, r.End, size-skipped, skipped)
}
