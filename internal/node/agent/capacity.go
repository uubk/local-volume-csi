// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"fmt"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/display"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// inodeRatioCeiling is one inode per 4 KiB block — the point beyond which
// files must be smaller than a single block, so nothing is gained by going
// higher.
const inodeRatioCeiling = 262144

// volumeAggregate is the per-pool sum over the LocalVolume objects
// assigned to it.
type volumeAggregate struct {
	allocatedBytes  int64
	usedBytes       int64
	inodesAllocated int64
	volumeCount     int32
}

// aggregateVolumes sums what one pool's volumes book and consume.
func aggregateVolumes(volumes []v1alpha1.LocalVolume, poolName string) volumeAggregate {
	var agg volumeAggregate
	for i := range volumes {
		volume := &volumes[i]
		if volume.Spec.PoolName != poolName {
			continue
		}
		agg.allocatedBytes += v1alpha1.ReservationFor(
			volume.Spec.RequestedBytes, volume.Spec.OvercommitPercent)
		agg.usedBytes += volume.Status.UsedBytes

		// The RATING, not status.appliedInodeLimit. The applied limit is
		// 0 in Account mode, so summing it reports
		// inodesAllocated: 0 across an entire Account-mode node -- the
		// mode the whole preflight workflow runs in, and inode
		// oversubscription is one of the ways preflight's question gets
		// the answer no.
		agg.inodesAllocated += volume.Status.InodeLimit
		agg.volumeCount++
	}
	return agg
}

// PoolStatusFor renders one pool's observed state.
func PoolStatusFor(
	pool v1alpha1.LocalVolumePool, facts *PoolFacts, volumes []v1alpha1.LocalVolume,
) v1alpha1.PoolStatus {
	status := v1alpha1.PoolStatus{
		Name:          pool.Name,
		Path:          pool.Spec.Path,
		ReservedBytes: pool.Spec.ReservedBytes,
	}

	// Volume-derived figures do not depend on the filesystem, so they are
	// reported even when it could not be inspected. The zeroing below is
	// about CAPACITY: a pool whose path failed to stat still knows how
	// many volumes are assigned to it and what they book, and an operator
	// staring at a NotReady node needs to see that those volumes are
	// stranded there rather than a row of zeros.
	agg := aggregateVolumes(volumes, pool.Name)
	status.AllocatedBytes = agg.allocatedBytes
	status.UsedBytes = agg.usedBytes
	status.InodesAllocated = agg.inodesAllocated
	status.VolumeCount = agg.volumeCount

	if facts == nil {
		return status
	}

	status.FilesystemID = fmt.Sprintf("0x%x", facts.FilesystemID)
	status.TotalBytes = int64(facts.TotalBytes)
	status.FilesystemAvailBytes = int64(facts.AvailBytes)
	status.InodesTotal = int64(facts.TotalInodes)
	status.InodesFree = int64(facts.FreeInodes)
	status.InodesMax = int64(facts.MaxInodes)

	// Zero capacityBytes derives the limit from the filesystem.
	status.PoolLimitBytes = pool.Spec.CapacityBytes
	if status.PoolLimitBytes == 0 {
		status.PoolLimitBytes = int64(facts.TotalBytes)
	}

	status.AllocatableBytes = pools.Allocatable(status.PoolLimitBytes,
		status.ReservedBytes, status.AllocatedBytes, status.FilesystemAvailBytes)

	status.EffectiveInodeLimitPerGiB = effectiveInodeRatio(pool, facts)
	return status
}

// effectiveInodeRatio resolves the pool's configured ratio against what the
// filesystem can actually back.
func effectiveInodeRatio(pool v1alpha1.LocalVolumePool, facts *PoolFacts) int64 {
	maxPerGiB := uint64(pool.Spec.MaxInodeLimitPerGiB)
	if maxPerGiB == 0 {
		maxPerGiB = inodeRatioCeiling
	}

	// A non-zero ratio is the admin's explicit decision and is used as-is,
	// clamped only by maxInodeLimitPerGiB.
	if pool.Spec.InodeLimitPerGiB > 0 {
		ratio := uint64(pool.Spec.InodeLimitPerGiB)
		if ratio > maxPerGiB {
			ratio = maxPerGiB
		}
		return int64(ratio)
	}

	// quota.DeriveInodeLimitPerGiB only applies the single ceiling it is
	// handed, but the effective ratio is a three-way minimum:
	// min(inodesMax/sizeGiB/2, 262144, maxInodeLimitPerGiB). Clamp
	// maxPerGiB against the 262144 ceiling here, before calling it, so the
	// ceiling always applies regardless of what maxInodeLimitPerGiB says.
	ceiling := maxPerGiB
	if ceiling > inodeRatioCeiling {
		ceiling = inodeRatioCeiling
	}

	// MaxInodes, not TotalInodes: limits derived from an estimate that falls
	// with free space would tighten on every volume as the pool fills.
	return int64(quota.DeriveInodeLimitPerGiB(facts.TotalBytes, facts.MaxInodes, ceiling))
}

// volumeInodeRatio resolves the inode ratio for ONE volume.
func volumeInodeRatio(
	pool v1alpha1.LocalVolumePool, volume *v1alpha1.LocalVolume, facts *PoolFacts,
) int64 {
	ratio := volume.Spec.InodeLimitPerGiB
	if ratio <= 0 {
		return effectiveInodeRatio(pool, facts)
	}
	if max := pool.Spec.MaxInodeLimitPerGiB; max > 0 && ratio > max {
		ratio = max
	}
	return ratio
}

// Rollup aggregates per-pool status into the top-level fields, which exist
// because printer columns need simple JSONPaths.
func Rollup(pools []v1alpha1.PoolStatus) v1alpha1.LocalVolumeNodeStatus {
	status := v1alpha1.LocalVolumeNodeStatus{
		PoolCount: int32(len(pools)),
	}

	// Per filesystem: its size and inode count once, and the sum of the
	// headroom its pools claim — capped at what the filesystem actually
	// has free.
	type filesystem struct {
		totalBytes  int64
		totalInodes int64
		availBytes  int64
		claimed     int64
	}
	byFilesystem := map[string]*filesystem{}
	var order []string

	for _, pool := range pools {
		status.AllocatedBytes += pool.AllocatedBytes
		status.UsedBytes += pool.UsedBytes
		status.VolumeCount += pool.VolumeCount
		status.InodesAllocated += pool.InodesAllocated

		// An unusable pool has no filesystem to attribute anything to.
		if pool.FilesystemID == "" {
			continue
		}

		fs, seen := byFilesystem[pool.FilesystemID]
		if !seen {
			fs = &filesystem{
				totalBytes:  pool.TotalBytes,
				totalInodes: pool.InodesTotal,
				availBytes:  pool.FilesystemAvailBytes,
			}
			byFilesystem[pool.FilesystemID] = fs
			order = append(order, pool.FilesystemID)
		}
		fs.claimed += pool.AllocatableBytes
	}

	for _, id := range order {
		fs := byFilesystem[id]
		status.CapacityBytes += fs.totalBytes
		status.InodesTotal += fs.totalInodes
		status.AllocatableBytes += min64(fs.claimed, fs.availBytes)
	}

	status.Display = &v1alpha1.LocalVolumeNodeDisplay{
		Capacity:  display.Bytes(status.CapacityBytes),
		Allocated: display.BytesOf(status.AllocatedBytes, status.CapacityBytes),
		Used:      display.BytesOf(status.UsedBytes, status.CapacityBytes),
		Available: display.Bytes(status.AllocatableBytes),
	}
	return status
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
