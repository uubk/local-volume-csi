// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"strings"
	"testing"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// poolWithWarn builds on the package's existing testPool
// (pools_test.go) rather than declaring a second pool literal --
// this package already carries a near-duplicate-helper item and does not
// need another.
func poolWithWarn(name string, percent int32) v1alpha1.LocalVolumePool {
	pool := testPool(name, nil, "")
	pool.Spec.InodeOversubscriptionWarnPercent = percent
	return pool
}

func statusWithInodes(name, filesystemID string, allocated, total int64) v1alpha1.PoolStatus {
	return v1alpha1.PoolStatus{
		Name:            name,
		FilesystemID:    filesystemID,
		InodesAllocated: allocated,
		InodesMax:       total,
	}
}

func TestInodeOversubscription(t *testing.T) {
	cases := []struct {
		name     string
		pools    []v1alpha1.LocalVolumePool
		statuses []v1alpha1.PoolStatus
		wantIDs  []string
		catches  string
	}{
		{
			name:  "within the estimate does not fire",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 400_000, 500_000),
			},
			catches: "a comparison written >= rather than >, which fires on every pool " +
				"whose limits exactly match the estimate -- and it is deliberate " +
				"that a condition True on every pool from creation teaches operators " +
				"to ignore it",
		},
		{
			name:  "exactly at the threshold does not fire",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 500_000, 500_000),
			},
			catches: "the boundary the row above only approaches. Oversubscription means " +
				"the sum EXCEEDS what the filesystem can deliver; equal is " +
				"fully subscribed, not oversubscribed",
		},
		{
			name:  "one inode over the threshold fires",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 500_001, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "a comparison written > with the operands swapped, or one that " +
				"compares against inodesFree rather than inodesTotal",
		},
		{
			name: "two pools on one filesystem are summed before comparing",
			pools: []v1alpha1.LocalVolumePool{
				poolWithWarn("default", 100), poolWithWarn("archive", 100),
			},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 300_000, 500_000),
				statusWithInodes("archive", "0x801", 300_000, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "a per-pool comparison. NEITHER pool crosses its estimate alone -- " +
				"300k against 500k each -- and together they claim 600k of a 500k " +
				"filesystem. This is the case that relies on this " +
				"function to catch, since the derived ratio bounds one pool to half " +
				"the filesystem and N pools therefore consume N x 50%",
		},
		{
			name: "two pools on DIFFERENT filesystems are not summed",
			pools: []v1alpha1.LocalVolumePool{
				poolWithWarn("default", 100), poolWithWarn("archive", 100),
			},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 300_000, 500_000),
				statusWithInodes("archive", "0x802", 300_000, 500_000),
			},
			catches: "summing across filesystems rather than within them. Same numbers " +
				"as the row above, so an implementation that ignores filesystemID " +
				"entirely passes that row and fails this one -- the two rows only " +
				"mean anything as a pair",
		},
		{
			name:  "a higher threshold raises the bar",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 200)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 900_000, 500_000),
			},
			catches: "hardcoding 100 and ignoring inodeOversubscriptionWarnPercent. " +
				"900k is 180% of the estimate and this pool asked not to be warned " +
				"below 200%",
		},
		{
			name:  "a higher threshold still fires once crossed",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 200)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 1_000_001, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "a threshold applied as an absolute number rather than a percent, " +
				"or applied to the allocated side instead of the estimate",
		},
		{
			name: "the lowest threshold wins when pools on one filesystem disagree",
			pools: []v1alpha1.LocalVolumePool{
				poolWithWarn("default", 300), poolWithWarn("archive", 100),
			},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 300_000, 500_000),
				statusWithInodes("archive", "0x801", 300_000, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "taking the FIRST pool's threshold, or the highest. 600k against a " +
				"500k estimate is under default's 300% and over archive's 100%. " +
				"Taking the first would let one pool's permissive setting silence a " +
				"warning its neighbour on the same disk configured",
		},
		{
			// Mirrors the row above with the pool order reversed. The row
			// above lists the high threshold (default, 300) first, so it
			// catches "take the first" and "take the highest" alike but
			// cannot distinguish either from "take the last", since the
			// last pool listed there (archive, 100) also happens to be
			// the minimum.
			name: "the lowest threshold wins regardless of which pool is listed first",
			pools: []v1alpha1.LocalVolumePool{
				poolWithWarn("archive", 100), poolWithWarn("default", 300),
			},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("archive", "0x801", 300_000, 500_000),
				statusWithInodes("default", "0x801", 300_000, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "taking the LAST pool's threshold. With the low threshold listed " +
				"first this time, a take-the-last bug would pick default's " +
				"permissive 300% and miss the warning archive's 100% earns -- the " +
				"row above alone cannot catch this, because there the last pool " +
				"listed happens to already be the minimum",
		},
		{
			name:  "a zero threshold falls back to 100",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 0)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 600_000, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "trusting the CRD default. This also runs against pools created " +
				"before the field existed, where it is absent and decodes as zero -- " +
				"and a zero threshold used literally makes every pool oversubscribed",
		},
		{
			name: "an unset threshold on one pool does not silence its neighbour's minimum",
			pools: []v1alpha1.LocalVolumePool{
				poolWithWarn("default", 0), poolWithWarn("archive", 300),
			},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x801", 300_000, 500_000),
				statusWithInodes("archive", "0x801", 300_000, 500_000),
			},
			wantIDs: []string{"0x801"},
			catches: "filtering on percent > 0 before taking the minimum, which drops " +
				"a pool with an unset threshold out of the comparison entirely " +
				"instead of normalising it to the default (100) first. default's " +
				"unset threshold is effectively 100, not 'no opinion' -- min(100, " +
				"300) = 100, and 600k against a 500k estimate is over 100%. " +
				"Skipping it lets archive's permissive 300% stand as the group's " +
				"threshold unopposed, which is exactly the failure mode this " +
				"function's own doc comment says the minimum exists to prevent",
		},
		{
			name:  "an uninspected pool is skipped",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
			statuses: []v1alpha1.PoolStatus{
				// No filesystemID: Inspect failed. InodesTotal is set
				// (nonzero) deliberately, unlike a real Inspect failure --
				// exceedsPercent's own estimate <= 0 guard would otherwise
				// mask a missing FilesystemID skip here too, and this row
				// would stop discriminating the one mutation it exists
				// for. A nonzero estimate isolates the skip.
				{Name: "default", InodesAllocated: 600_000, InodesMax: 500_000},
			},
			catches: "comparing against a filesystem that was never attributed an ID, " +
				"which makes every uninspectable pool oversubscribed -- stacking a " +
				"spurious warning on top of the Ready: False the node already " +
				"reports",
		},
		{
			// Unlike the row above, FilesystemID IS set here -- Inspect
			// succeeded -- but InodesTotal is genuinely zero. Not an XFS
			// case (XFS never reports f_files == 0), but
			// InodeOversubscription is exported and takes an arbitrary
			// estimate, and a filesystem that legitimately reports no
			// inode ceiling (btrfs, or tmpfs advertising unlimited
			// inodes) must not be treated as "the ceiling is already
			// exceeded".
			name:  "a filesystem legitimately reporting zero inodes does not fire",
			pools: []v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
			statuses: []v1alpha1.PoolStatus{
				statusWithInodes("default", "0x900", 600_000, 0),
			},
			catches: "exceedsPercent's guard reading estimate < 0 instead of " +
				"estimate <= 0, which would make any positive allocated count " +
				"look like it exceeds a zero estimate and fire on every pool of a " +
				"filesystem that reports no inode ceiling at all -- worse than not " +
				"having the condition",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := InodeOversubscription(tc.pools, tc.statuses)

			var gotIDs []string
			for _, over := range got {
				gotIDs = append(gotIDs, over.FilesystemID)
			}
			if len(gotIDs) != len(tc.wantIDs) {
				t.Fatalf("fired for %q, want %q\ncatches: %s",
					gotIDs, tc.wantIDs, tc.catches)
			}
			for i := range gotIDs {
				if gotIDs[i] != tc.wantIDs[i] {
					t.Fatalf("fired for %q, want %q\ncatches: %s",
						gotIDs, tc.wantIDs, tc.catches)
				}
			}
		})
	}
}

// TestInodeOversubscriptionMessageNamesTheNumbers pins the operator-facing
// string. The worked example is
// "Σ inode limits (812.5M) exceeds filesystem maximum (524.3M)".
func TestInodeOversubscriptionMessageNamesTheNumbers(t *testing.T) {
	over := InodeOversubscription(
		[]v1alpha1.LocalVolumePool{poolWithWarn("default", 100)},
		[]v1alpha1.PoolStatus{
			statusWithInodes("default", "0x801", 812_500_000, 524_288_000),
		},
	)
	if len(over) != 1 {
		t.Fatalf("fired %d times, want 1", len(over))
	}
	message := DescribeOversubscription(over)
	for _, want := range []string{"812.5M", "524.3M", "default", "0x801"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not contain %q; an operator reading this "+
				"condition needs the two numbers and the pool to act on it "+
				"", message, want)
		}
	}
}
