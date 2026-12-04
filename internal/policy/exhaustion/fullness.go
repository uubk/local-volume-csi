// SPDX-License-Identifier: Apache-2.0

package exhaustion

import "github.com/uubk/local-volume-csi/api/v1alpha1"

// Fullness is a percentage on each of the two axes a filesystem, or a
// volume, can be exhausted on. Whole percents, rounded
// DOWN: 94.999% reads 94, so a pool a byte under high water does not
// trip the taint a point early.
type Fullness struct {
	Blocks int32
	Inodes int32
}

// Max is the axis the taint keys on: the larger percent, blocks winning
// a tie so the message an operator reads is stable.
func (f Fullness) Max() (int32, string) {
	if f.Inodes > f.Blocks {
		return f.Inodes, AxisInodes
	}
	return f.Blocks, AxisBlocks
}

// PoolFullness is the pool's filesystem fullness from the figures the
// node agent already publishes: blocks from totalBytes and
// filesystemAvailBytes (Bavail, so the filesystem's own reserve counts
// as used, which is what a write sees), inodes from inodesTotal and
// inodesFree. inodesTotal falls with free space, so on a filesystem
// filling up with data this stays low and the block axis decides.
func PoolFullness(status v1alpha1.PoolStatus) (Fullness, bool) {
	if status.TotalBytes <= 0 || status.InodesTotal <= 0 {
		return Fullness{}, false
	}
	return Fullness{
		Blocks: percentOf(status.TotalBytes-status.FilesystemAvailBytes, status.TotalBytes),
		Inodes: percentOf(status.InodesTotal-status.InodesFree, status.InodesTotal),
	}, true
}

// VolumeFullness is a volume's usage against its RATING on both axes:
// Spec.requestedBytes for blocks and status.inodeLimit for
// inodes -- never the applied limits, which are zero in Account mode.
// An axis whose rating is zero (a volume the agent has not rated yet)
// reads 0 rather than dividing by zero.
func VolumeFullness(volume *v1alpha1.LocalVolume) Fullness {
	return Fullness{
		Blocks: percentOf(volume.Status.UsedBytes, volume.Spec.RequestedBytes),
		Inodes: percentOf(volume.Status.InodesUsed, volume.Status.InodeLimit),
	}
}

// percentOf is 100*used/total rounded down, 0 for a non-positive total.
// int64 arithmetic: used*100 cannot overflow below 92 PiB, which is
// where api/v1alpha1/reservation.go already documents the same bound.
func percentOf(used, total int64) int32 {
	if total <= 0 || used <= 0 {
		return 0
	}
	return int32(used * 100 / total)
}

// CRD defaults, restated here because the fake client runs no CRD
// defaulting and a pool stored before a field existed decodes zero --
// the same argument internal/node/agent/oversubscription.go makes for
// defaultInodeOversubscriptionWarnPercent. test/api's
// assertDefaultExhaustion pins the CRD side; TestPolicyFor pins this
// side; the two are maintained by hand and must agree.
const (
	defaultHighWaterPercent        int32 = 95
	defaultLowWaterPercent         int32 = 85
	defaultMinTaintDurationSeconds int32 = 300
)

var (
	defaultVolumeEventThresholds = []int32{75, 90, 95, 100}
	defaultPoolEventThresholds   = []int32{75, 90, 95}
)

// PolicyFor is the pool's EFFECTIVE exhaustion policy: the
// CRD defaults for a nil block; a zero water mark or dwell filled with
// its default; an EMPTY thresholds slice left empty (an operator who
// set [] asked for no events on that axis) and a NIL one
// defaulted. A zero dwell is read as "unset", not "no dwell": the
// stored zero of a pool written before the field existed is the far
// commoner case, and the e2e sets a short dwell with a small positive
// number.
func PolicyFor(pool *v1alpha1.LocalVolumePool) v1alpha1.ExhaustionPolicy {
	var policy v1alpha1.ExhaustionPolicy
	if pool != nil && pool.Spec.Exhaustion != nil {
		policy = *pool.Spec.Exhaustion.DeepCopy()
	}
	if policy.OutOfSpacePolicy == "" {
		policy.OutOfSpacePolicy = v1alpha1.OutOfSpaceDisabled
	}
	if policy.HighWaterPercent == 0 {
		policy.HighWaterPercent = defaultHighWaterPercent
	}
	if policy.LowWaterPercent == 0 {
		policy.LowWaterPercent = defaultLowWaterPercent
	}
	if policy.MinTaintDurationSeconds == 0 {
		policy.MinTaintDurationSeconds = defaultMinTaintDurationSeconds
	}
	if policy.VolumeEventThresholdsPercent == nil {
		policy.VolumeEventThresholdsPercent = append([]int32(nil), defaultVolumeEventThresholds...)
	}
	if policy.PoolEventThresholdsPercent == nil {
		policy.PoolEventThresholdsPercent = append([]int32(nil), defaultPoolEventThresholds...)
	}
	return policy
}
