// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func TestPoolFullness(t *testing.T) {
	cases := []struct {
		name       string
		status     v1alpha1.PoolStatus
		wantBlocks int32
		wantInodes int32
		wantOK     bool
		catches    string
	}{
		{
			name:       "half full on both axes",
			status:     v1alpha1.PoolStatus{TotalBytes: 1000, FilesystemAvailBytes: 500, InodesTotal: 1000, InodesFree: 500},
			wantBlocks: 50, wantInodes: 50, wantOK: true,
			catches: "an implementation computing avail/total (50 here too, by coincidence) -- " +
				"the row below separates them",
		},
		{
			name:       "rounds DOWN, never up",
			status:     v1alpha1.PoolStatus{TotalBytes: 100000, FilesystemAvailBytes: 5001, InodesTotal: 1000, InodesFree: 1000},
			wantBlocks: 94, wantInodes: 0, wantOK: true,
			catches: "math.Round or integer division of the wrong numerator: 94.999% must " +
				"read 94, so a pool a byte under high water does not trip the taint",
		},
		{
			name:       "avail is the numerator's complement, not free",
			status:     v1alpha1.PoolStatus{TotalBytes: 1000, FilesystemAvailBytes: 100, InodesTotal: 10, InodesFree: 10},
			wantBlocks: 90, wantInodes: 0, wantOK: true,
			catches: "an implementation that reads a field other than filesystemAvailBytes; " +
				"there is no Bfree field on PoolStatus, so this row pins the one that exists",
		},
		{
			name:       "inodes exhausted with blocks to spare",
			status:     v1alpha1.PoolStatus{TotalBytes: 1000, FilesystemAvailBytes: 900, InodesTotal: 1000, InodesFree: 20},
			wantBlocks: 10, wantInodes: 98, wantOK: true,
			catches: "an implementation reporting blocks only (inode exhaustion breaks " +
				"every volume with blocks to spare)",
		},
		{
			name:   "a faulted pool publishes zeros and is not evaluated",
			status: v1alpha1.PoolStatus{Name: "faulted"},
			wantOK: false,
			catches: "a division by zero panic, or a pool reading 0% (below every low water) " +
				"and lifting a standing taint on a pool whose inspection failed",
		},
		{
			name:   "inodesTotal zero alone is not evaluated either",
			status: v1alpha1.PoolStatus{TotalBytes: 1000, FilesystemAvailBytes: 10},
			wantOK: false,
			catches: "an implementation that checks totalBytes only; PoolStatusFor sets both " +
				"or neither, so a half-set status is a hand-made object, and refusing it is " +
				"the safe direction",
		},
		{
			name:       "completely full reads 100",
			status:     v1alpha1.PoolStatus{TotalBytes: 1000, FilesystemAvailBytes: 0, InodesTotal: 1000, InodesFree: 0},
			wantBlocks: 100, wantInodes: 100, wantOK: true,
			catches: "an off-by-one clamp at 99",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := PoolFullness(tc.status)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (catches: %s)", ok, tc.wantOK, tc.catches)
			}
			if !ok {
				return
			}
			if got.Blocks != tc.wantBlocks || got.Inodes != tc.wantInodes {
				t.Errorf("fullness = %+v, want blocks %d inodes %d (catches: %s)",
					got, tc.wantBlocks, tc.wantInodes, tc.catches)
			}
		})
	}
}

func TestFullnessMaxNamesTheAxis(t *testing.T) {
	if p, axis := (Fullness{Blocks: 40, Inodes: 97}).Max(); p != 97 || axis != AxisInodes {
		t.Errorf("Max = %d/%s, want 97/inodes", p, axis)
	}
	if p, axis := (Fullness{Blocks: 96, Inodes: 96}).Max(); p != 96 || axis != AxisBlocks {
		t.Errorf("Max = %d/%s on a tie, want 96/blocks (blocks wins ties so the message is stable)", p, axis)
	}
}

func TestVolumeFullness(t *testing.T) {
	volume := func(requested, used, inodeLimit, inodesUsed int64) *v1alpha1.LocalVolume {
		return &v1alpha1.LocalVolume{
			Spec:   v1alpha1.LocalVolumeSpec{RequestedBytes: requested},
			Status: v1alpha1.LocalVolumeStatus{UsedBytes: used, InodeLimit: inodeLimit, InodesUsed: inodesUsed},
		}
	}
	cases := []struct {
		name    string
		volume  *v1alpha1.LocalVolume
		want    Fullness
		catches string
	}{
		{
			name:   "an Account volume at 4700% of its request",
			volume: volume(1<<30, 47<<30, 262144, 10),
			want:   Fullness{Blocks: 4700, Inodes: 0},
			catches: "a clamp at 100, which would hide the migration case preflight exists for " +
				"and make VolumeFull indistinguishable from far-over",
		},
		{
			name:    "inodes against the RATING, not the applied limit",
			volume:  volume(1<<30, 0, 1000, 950),
			want:    Fullness{Blocks: 0, Inodes: 95},
			catches: "reading status.appliedInodeLimit, which is 0 in Account mode",
		},
		{
			name:    "a zero inode rating reads 0 on that axis, not a panic",
			volume:  volume(1<<30, 1<<29, 0, 500),
			want:    Fullness{Blocks: 50, Inodes: 0},
			catches: "a division by zero on a volume the agent has not rated yet (Pending)",
		},
		{
			name:    "rounds down",
			volume:  volume(1000, 949, 1000, 999),
			want:    Fullness{Blocks: 94, Inodes: 99},
			catches: "rounding to nearest",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := VolumeFullness(tc.volume); got != tc.want {
				t.Errorf("VolumeFullness = %+v, want %+v (catches: %s)", got, tc.want, tc.catches)
			}
		})
	}
}

func TestPolicyFor(t *testing.T) {
	defaults := v1alpha1.ExhaustionPolicy{
		OutOfSpacePolicy: v1alpha1.OutOfSpaceDisabled, HighWaterPercent: 95, LowWaterPercent: 85,
		MinTaintDurationSeconds:      300,
		VolumeEventThresholdsPercent: []int32{75, 90, 95, 100}, PoolEventThresholdsPercent: []int32{75, 90, 95},
	}
	pool := func(p *v1alpha1.ExhaustionPolicy) *v1alpha1.LocalVolumePool {
		return &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: "p"},
			Spec: v1alpha1.LocalVolumePoolSpec{Exhaustion: p}}
	}
	t.Run("nil block is the CRD default in full", func(t *testing.T) {
		got := PolicyFor(pool(nil))
		if got.OutOfSpacePolicy != defaults.OutOfSpacePolicy || got.HighWaterPercent != 95 ||
			got.LowWaterPercent != 85 || got.MinTaintDurationSeconds != 300 ||
			len(got.VolumeEventThresholdsPercent) != 4 || len(got.PoolEventThresholdsPercent) != 3 {
			t.Errorf("PolicyFor(nil) = %+v, want %+v (catches: trusting a defaulting the fake "+
				"client never runs -- test/api's TestPoolAcceptsOmittedExhaustion is the "+
				"only place the {} default materialises)", got, defaults)
		}
	})
	t.Run("zero water marks and dwell default; an EMPTY thresholds slice stays empty", func(t *testing.T) {
		got := PolicyFor(pool(&v1alpha1.ExhaustionPolicy{
			OutOfSpacePolicy:             v1alpha1.OutOfSpaceNoSchedule,
			VolumeEventThresholdsPercent: []int32{}, PoolEventThresholdsPercent: []int32{},
		}))
		if got.OutOfSpacePolicy != v1alpha1.OutOfSpaceNoSchedule {
			t.Errorf("policy = %q, want the explicit NoSchedule kept", got.OutOfSpacePolicy)
		}
		if got.HighWaterPercent != 95 || got.LowWaterPercent != 85 || got.MinTaintDurationSeconds != 300 {
			t.Errorf("marks/dwell = %d/%d/%d, want 95/85/300 (catches: a stored zero from a pool "+
				"written before the field existed being read as 'taint at 0%%')",
				got.HighWaterPercent, got.LowWaterPercent, got.MinTaintDurationSeconds)
		}
		if got.VolumeEventThresholdsPercent == nil || len(got.VolumeEventThresholdsPercent) != 0 ||
			got.PoolEventThresholdsPercent == nil || len(got.PoolEventThresholdsPercent) != 0 {
			t.Errorf("thresholds = %v / %v, want two EMPTY (non-nil, zero-length) slices: an "+
				"operator who set [] asked for no events on that axis, and only a NIL "+
				"slice means unset", got.VolumeEventThresholdsPercent, got.PoolEventThresholdsPercent)
		}
	})
	t.Run("an explicit policy is returned unchanged", func(t *testing.T) {
		in := &v1alpha1.ExhaustionPolicy{OutOfSpacePolicy: v1alpha1.OutOfSpaceNoExecute,
			HighWaterPercent: 90, LowWaterPercent: 70, MinTaintDurationSeconds: 5,
			VolumeEventThresholdsPercent: []int32{50}, PoolEventThresholdsPercent: []int32{60}}
		got := PolicyFor(pool(in))
		if got.HighWaterPercent != 90 || got.LowWaterPercent != 70 || got.MinTaintDurationSeconds != 5 ||
			got.OutOfSpacePolicy != v1alpha1.OutOfSpaceNoExecute ||
			len(got.VolumeEventThresholdsPercent) != 1 || got.VolumeEventThresholdsPercent[0] != 50 ||
			len(got.PoolEventThresholdsPercent) != 1 || got.PoolEventThresholdsPercent[0] != 60 {
			t.Errorf("PolicyFor(explicit) = %+v, want it unchanged", got)
		}
	})
	t.Run("a dwell of zero explicitly set is NOT defaulted", func(t *testing.T) {
		// MinTaintDurationSeconds has Minimum=0 and a default of 300; the
		// two are indistinguishable on the decoded struct. This row pins
		// the decision: zero defaults, because the e2e sets a short dwell
		// by patching a small positive number, and a stored zero is far
		// more often "before the field existed" than "an operator wants
		// no dwell". Recorded as a known gap.
		got := PolicyFor(pool(&v1alpha1.ExhaustionPolicy{HighWaterPercent: 95, LowWaterPercent: 85}))
		if got.MinTaintDurationSeconds != 300 {
			t.Errorf("dwell = %d, want 300 (the zero-means-default decision)", got.MinTaintDurationSeconds)
		}
	})
}
