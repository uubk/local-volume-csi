// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// This file answers spec open question 1: are XFS's statfs inode
// figures a usable proxy for a pool's inode capacity? The measurements are
// the deliverable, so every test logs the raw numbers it observed.

// defaultInodeLimitPerGiB mirrors LocalVolumePool.spec.inodeLimitPerGiB's
// documented default. Used to relate the measured ceiling to the
// sum of limits an actual pool would hand out.
const defaultInodeLimitPerGiB = 262144

// inodeSample is one (fill level, kernel estimate) observation.
type inodeSample struct {
	usedPercent float64
	total       uint64 // statfs f_files
	free        uint64 // statfs f_ffree
	availBytes  uint64
}

func (s inodeSample) String() string {
	return fmt.Sprintf("used=%5.1f%% TotalInodes=%d FreeInodes=%d AvailBytes=%d",
		s.usedPercent, s.total, s.free, s.availBytes)
}

// sampleInodes reads capacity and expresses the fill level as a percentage
// of the total. Bavail excludes root-reserved blocks, so this saturates a
// little below 100% on a genuinely full filesystem.
func sampleInodes(t *testing.T, mnt string) inodeSample {
	t.Helper()
	c, err := quota.GetCapacity(mnt)
	if err != nil {
		t.Fatalf("GetCapacity(%s): %v", mnt, err)
	}
	if c.TotalBytes == 0 {
		t.Fatalf("GetCapacity(%s) reported zero TotalBytes", mnt)
	}
	return inodeSample{
		usedPercent: 100 * float64(c.TotalBytes-c.AvailBytes) / float64(c.TotalBytes),
		total:       c.TotalInodes,
		free:        c.FreeInodes,
		availBytes:  c.AvailBytes,
	}
}

// fillSeries consumes the filesystem in stepMiB increments, sampling the
// kernel's inode estimate before the first write and after every step. It
// stops early once the filesystem refuses writes, which is a legitimate end
// of the series rather than a failure.
func fillSeries(t *testing.T, mnt string, stepMiB, steps int) []inodeSample {
	t.Helper()

	series := []inodeSample{sampleInodes(t, mnt)}
	chunk := make([]byte, 1<<20)
	written := 0

	for step := 0; step < steps; step++ {
		full := false
		for i := 0; i < stepMiB; i++ {
			p := filepath.Join(mnt, fmt.Sprintf("fill-%05d", written))
			if err := os.WriteFile(p, chunk, 0o600); err != nil {
				full = true // ENOSPC is fine; we filled it
				break
			}
			written++
		}
		syncFS(t, mnt)
		series = append(series, sampleInodes(t, mnt))
		if full {
			break
		}
	}

	t.Logf("wrote %d MiB in %d samples", written, len(series)-1)
	for i, s := range series {
		t.Logf("  [%2d] %s", i, s)
	}
	return series
}

// assertNonIncreasing is the property the inode budget rests on: the estimate may fall
// as space is consumed, but it must never rise. A rising estimate would mean
// a pool could silently leave oversubscription without anything improving.
func assertNonIncreasing(t *testing.T, series []inodeSample) {
	t.Helper()
	for i := 1; i < len(series); i++ {
		if series[i].total > series[i-1].total {
			t.Errorf("TotalInodes grew as the filesystem filled: sample %d = %d -> sample %d = %d "+
				"(used %.1f%% -> %.1f%%); the model assumes it shrinks or holds",
				i-1, series[i-1].total, i, series[i].total,
				series[i-1].usedPercent, series[i].usedPercent)
		}
		if series[i].total == 0 {
			t.Errorf("TotalInodes fell to zero at sample %d (used %.1f%%); the estimate is unusable there",
				i, series[i].usedPercent)
		}
	}
}

// mkfs.xfs reduces imaxpct on larger filesystems, so the inode ceiling is
// not a fixed fraction. Record what we actually observe.
func TestInodeEstimateAcrossImaxpct(t *testing.T) {
	testutil.RequireRoot(t)

	ceilings := map[int]uint64{}

	for _, pct := range []int{0 /* mkfs default */, 1, 5, 25} {
		t.Run(fmt.Sprintf("imaxpct=%d", pct), func(t *testing.T) {
			mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, Imaxpct: pct})
			c, err := quota.GetCapacity(mnt)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("imaxpct=%d: TotalInodes=%d FreeInodes=%d TotalBytes=%d AvailBytes=%d",
				pct, c.TotalInodes, c.FreeInodes, c.TotalBytes, c.AvailBytes)

			if c.TotalInodes == 0 {
				t.Error("statfs reported zero total inodes; the estimate is unusable here")
			}
			if c.FreeInodes > c.TotalInodes {
				t.Errorf("FreeInodes %d exceeds TotalInodes %d", c.FreeInodes, c.TotalInodes)
			}
			// Freshly made filesystem: essentially every inode slot is free.
			// A stub returning a constant pair would not track this.
			if c.FreeInodes < c.TotalInodes*99/100 {
				t.Errorf("FreeInodes = %d of TotalInodes = %d on an empty filesystem, want free ≈ total",
					c.FreeInodes, c.TotalInodes)
			}
			ceilings[pct] = c.TotalInodes
		})
	}

	if t.Failed() {
		return
	}

	// The ceiling must reflect the geometry mkfs was asked for. If it did
	// not, statfs would be reporting something unrelated to imaxpct and the
	// "capped by imaxpct" story would be wrong.
	if !(ceilings[1] < ceilings[5] && ceilings[5] < ceilings[25]) {
		t.Errorf("inode ceiling does not order with imaxpct: 1%%=%d 5%%=%d 25%%=%d",
			ceilings[1], ceilings[5], ceilings[25])
	}
	// mkfs.xfs picks 25%% below 1 TiB, so the default must match imaxpct=25
	// on this 512 MiB fixture. A change here means the mkfs default tiers
	// moved and this needs remeasuring.
	if ceilings[0] != ceilings[25] {
		t.Errorf("mkfs default ceiling %d != imaxpct=25 ceiling %d; the mkfs.xfs default tier changed",
			ceilings[0], ceilings[25])
	}
	t.Logf("ceilings on a 512 MiB XFS: default=%d imaxpct1=%d imaxpct5=%d imaxpct25=%d",
		ceilings[0], ceilings[1], ceilings[5], ceilings[25])
}

// The estimate is pinned flat across the normal operating range and falls
// only once the filesystem is near-full — it never grows. Confirm that
// shape, not a smoothly shrinking one: the design and capacity.go were both
// corrected to this measured behavior, and an outdated "moves predictably
// downward" expectation here would silently drift from what they now claim.
func TestInodeEstimateFallsOnlyNearFull(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	// 40 MiB steps across a 512 MiB filesystem: enough resolution to see
	// where the estimate starts moving, cheap enough to run every time.
	series := fillSeries(t, mnt, 40, 12)

	before, after := series[0], series[len(series)-1]
	t.Logf("inodes before=%d after=%d (delta %d)",
		before.total, after.total, int64(after.total)-int64(before.total))
	t.Logf("free bytes before=%d after=%d", before.availBytes, after.availBytes)

	if after.availBytes >= before.availBytes {
		t.Fatal("filesystem did not actually fill; test is not measuring anything")
	}
	assertNonIncreasing(t, series)

	// At the mkfs default (imaxpct=25) the estimate does eventually track
	// free space, once free space falls below the imaxpct cap.
	if after.total >= before.total {
		t.Errorf("TotalInodes did not fall at all across %.1f%% -> %.1f%% utilisation (%d -> %d)",
			before.usedPercent, after.usedPercent, before.total, after.total)
	}
}

func TestInodeEstimateIsPinnedByImaxpctUntilNearlyFull(t *testing.T) {
	testutil.RequireRoot(t)

	for _, pct := range []int{5, 1} {
		t.Run(fmt.Sprintf("imaxpct=%d", pct), func(t *testing.T) {
			mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, Imaxpct: pct})
			series := fillSeries(t, mnt, 40, 10) // up to ~400 MiB of 512 MiB
			assertNonIncreasing(t, series)

			empty := series[0]
			last := series[len(series)-1]
			if last.usedPercent < 75 {
				t.Fatalf("only reached %.1f%% utilisation; not far enough to say anything", last.usedPercent)
			}
			if last.total != empty.total {
				t.Logf("estimate moved: %d -> %d between %.1f%% and %.1f%% used",
					empty.total, last.total, empty.usedPercent, last.usedPercent)
			}

			// The pinning claim, stated as an assertion: while more than
			// imaxpct% of the filesystem is still free, the estimate has
			// not moved at all. A 1-point margin absorbs the difference
			// between f_blocks (which excludes the log) and sb_dblocks
			// (which maxicount is computed from).
			for i, s := range series {
				freePercent := 100 - s.usedPercent
				if freePercent <= float64(pct)+1 {
					continue
				}
				if s.total != empty.total {
					t.Errorf("estimate moved at sample %d while %.1f%% of the filesystem was still free "+
						"(%d -> %d); expected it pinned at the imaxpct=%d cap above %d%% free",
						i, freePercent, empty.total, s.total, pct, pct)
				}
			}
			t.Logf("imaxpct=%d: estimate pinned at %d from 0%% to %.1f%% utilisation",
				pct, empty.total, last.usedPercent)
		})
	}
}

// tempDirFreeBytes reports free space where testutil.NewFS will place its
// backing images.
func tempDirFreeBytes(t *testing.T) uint64 {
	t.Helper()
	var sfs unix.Statfs_t
	if err := unix.Statfs(os.TempDir(), &sfs); err != nil {
		t.Fatalf("statfs %s: %v", os.TempDir(), err)
	}
	return sfs.Bavail * uint64(sfs.Bsize)
}

// The inode ceiling is not a fixed fraction of filesystem size, because
// mkfs.xfs steps imaxpct down as the filesystem grows: 25% below 1 TiB, 5%
// from 1 TiB, 1% above 50 TiB. The consequence is a ceiling that is not even
// monotonic in filesystem size — a 1.5 TiB filesystem reports fewer usable
// inodes than a 512 GiB one.
func TestInodeEstimateAcrossFilesystemSizes(t *testing.T) {
	testutil.RequireRoot(t)

	// Largest fixture below writes roughly 750 MiB of log; leave headroom.
	const needBytes = 3 << 30
	if free := tempDirFreeBytes(t); free < needBytes {
		t.Skipf("need %d bytes free in %s for sparse multi-TiB images, have %d",
			needBytes, os.TempDir(), free)
	}

	sizes := []struct {
		name   string
		sizeMB int
	}{
		{"512MiB", 512},
		{"8GiB", 8 << 10},
		{"512GiB", 512 << 10},
		{"1.5TiB", 1536 << 10},
	}

	ceilings := map[string]uint64{}

	for _, sz := range sizes {
		t.Run(sz.name, func(t *testing.T) {
			mnt := testutil.NewFS(t, testutil.Options{SizeMB: sz.sizeMB})
			c, err := quota.GetCapacity(mnt)
			if err != nil {
				t.Fatal(err)
			}
			if c.TotalInodes == 0 {
				t.Fatal("statfs reported zero total inodes")
			}

			gib := float64(c.TotalBytes) / (1 << 30)
			perGiB := float64(c.TotalInodes) / gib

			// The allocation fraction at which a pool using the default
			// inodeLimitPerGiB would trip inodeOversubscriptionWarnPercent:
			// 100. Σ limits = perGiB_limit × allocatedGiB, ceiling = TotalInodes.
			breakEven := perGiB / defaultInodeLimitPerGiB

			t.Logf("%s: TotalBytes=%d (%.1f GiB) TotalInodes=%d FreeInodes=%d",
				sz.name, c.TotalBytes, gib, c.TotalInodes, c.FreeInodes)
			t.Logf("%s: %.0f inodes/GiB of filesystem vs default inodeLimitPerGiB=%d "+
				"-> oversubscription warning trips at %.0f%% of capacity allocated",
				sz.name, perGiB, defaultInodeLimitPerGiB, 100*breakEven)

			ceilings[sz.name] = c.TotalInodes

			// Below 1 TiB mkfs uses imaxpct=25, which is comfortably above
			// the default limit ratio; at and above 1 TiB it uses 5% and the
			// default configuration is oversubscribed before the pool is
			// half allocated. Assert both, so a change in either the mkfs
			// tiers or our default is caught and the estimate revisited.
			if sz.name == "1.5TiB" && breakEven >= 0.5 {
				t.Errorf("expected the default inodeLimitPerGiB to exceed the ceiling below 50%% "+
					"allocation on a 1.5 TiB filesystem, got break-even at %.1f%%; the derivation needs remeasuring",
					100*breakEven)
			}
			if sz.name == "512GiB" && breakEven < 1.0 {
				t.Errorf("default inodeLimitPerGiB now oversubscribes a 512 GiB filesystem "+
					"(break-even %.1f%%); the derivation needs remeasuring", 100*breakEven)
			}
		})
	}

	if t.Failed() {
		return
	}

	// The headline: three times the filesystem, fewer inodes.
	if ceilings["1.5TiB"] >= ceilings["512GiB"] {
		t.Errorf("expected the 1.5 TiB ceiling (%d) to be BELOW the 512 GiB ceiling (%d) "+
			"because mkfs.xfs drops imaxpct from 25%% to 5%% at 1 TiB; the tiering changed",
			ceilings["1.5TiB"], ceilings["512GiB"])
	}
	t.Logf("ceilings by size: %v", ceilings)
}

// MaxInodes is the estimate an empty filesystem gives, and stays there.
func TestMaxInodesIsTheEmptyEstimateAndDoesNotFall(t *testing.T) {
	testutil.RequireRoot(t)
	for _, pct := range []int{1, 5, 25, 100} {
		t.Run(fmt.Sprintf("imaxpct=%d", pct), func(t *testing.T) {
			mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, Imaxpct: pct})
			empty, err := quota.GetCapacity(mnt)
			if err != nil {
				t.Fatal(err)
			}
			// The kernel rounds its cap down to whole chunks of 64 inodes. At 100
			// percent the filesystem's own metadata also takes a share of what the
			// geometry alone allows.
			slack := uint64(64)
			if pct == 100 {
				slack = empty.MaxInodes / 5
			}
			if empty.MaxInodes < empty.TotalInodes || empty.MaxInodes-empty.TotalInodes > slack {
				t.Errorf("MaxInodes = %d, TotalInodes = %d on an empty filesystem", empty.MaxInodes, empty.TotalInodes)
			}

			testutil.Fill(t, mnt)
			full, err := quota.GetCapacity(mnt)
			if err != nil {
				t.Fatal(err)
			}
			if full.MaxInodes != empty.MaxInodes {
				t.Errorf("MaxInodes went from %d to %d as the filesystem filled", empty.MaxInodes, full.MaxInodes)
			}
			if full.TotalInodes >= empty.TotalInodes/10 {
				t.Errorf("TotalInodes is still %d of %d: the filesystem is not full, so this shows nothing",
					full.TotalInodes, empty.TotalInodes)
			}
		})
	}
}
