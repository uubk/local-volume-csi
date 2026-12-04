// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func setupProject(t *testing.T, id uint32) (mnt, dir string) {
	t.Helper()
	testutil.RequireRoot(t)
	mnt = testutil.NewFS(t, testutil.Options{SizeMB: 512})
	dir = filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetProjectID(dir, id); err != nil {
		t.Fatal(err)
	}
	return mnt, dir
}

func syncFS(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// Read-only handle opened solely to give Syncfs below an fd; the flush
	// this helper exists for is that syscall, not the Close.
	defer func() { _ = f.Close() }()
	if err := unix.Syncfs(int(f.Fd())); err != nil {
		t.Fatalf("syncfs: %v", err)
	}
}

func TestSetAndGetLimits(t *testing.T) {
	mnt, _ := setupProject(t, 1001)

	const blocks = 16 << 20 // 16 MiB
	const inodes = 4096
	if err := quota.SetLimits(mnt, 1001, blocks, inodes); err != nil {
		t.Fatalf("SetLimits: %v", err)
	}

	u, err := quota.GetUsage(mnt, 1001)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if u.BlockLimit != blocks {
		t.Errorf("BlockLimit = %d, want %d", u.BlockLimit, blocks)
	}
	if u.InodeLimit != inodes {
		t.Errorf("InodeLimit = %d, want %d", u.InodeLimit, inodes)
	}
}

// Accounting is independent of enforcement — the property Account mode is
// built on.
func TestUsageIsReportedWithoutLimits(t *testing.T) {
	mnt, dir := setupProject(t, 1002)

	payload := make([]byte, 1<<20) // 1 MiB
	if err := os.WriteFile(filepath.Join(dir, "data"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	syncFS(t, dir)

	u, err := quota.GetUsage(mnt, 1002)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if u.BlockLimit != 0 {
		t.Errorf("BlockLimit = %d, want 0 (unlimited)", u.BlockLimit)
	}
	if u.BlockBytes < 1<<20 {
		t.Errorf("BlockBytes = %d, want at least 1 MiB accounted", u.BlockBytes)
	}
	if u.InodeCount == 0 {
		t.Error("InodeCount should count the file we created")
	}
}

// TestSetLimitsRoundsUpSubBlockRequests guards against a fail-open
// inversion: XFS counts block limits in 512-byte units, and truncating
// division rounds a request under 512 bytes down to 0 hard-limit blocks —
// which the kernel reads as UNLIMITED, not "smaller than requested". A
// caller asking for a tight limit must never silently get no limit at all.
func TestSetLimitsRoundsUpSubBlockRequests(t *testing.T) {
	mnt, _ := setupProject(t, 1004)

	const requested = 400 // not a multiple of 512
	const inodes = 10
	if err := quota.SetLimits(mnt, 1004, requested, inodes); err != nil {
		t.Fatalf("SetLimits: %v", err)
	}

	u, err := quota.GetUsage(mnt, 1004)
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if u.BlockLimit == 0 {
		t.Fatalf("BlockLimit = 0 (UNLIMITED) for a non-zero request of %d bytes; "+
			"truncating division rounded it down to no limit at all", requested)
	}
	if u.BlockLimit < requested {
		t.Errorf("BlockLimit = %d, want >= requested %d bytes", u.BlockLimit, requested)
	}
}

// TestTheBlockLimitRoundTripRoundsUpToFBsize pins the OTHER half of the
// rounding above, and it is written as a test rather than left implicit
// because internal/node/agent DEPENDS on the exact quantity.
func TestTheBlockLimitRoundTripRoundsUpToFBsize(t *testing.T) {
	testutil.RequireRoot(t)

	for _, blockSize := range []int{0, 1024} {
		name := "mkfs default block size"
		if blockSize > 0 {
			name = fmt.Sprintf("-b size=%d", blockSize)
		}
		t.Run(name, func(t *testing.T) {
			mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, BlockSizeBytes: blockSize})
			if err := quota.SetProjectID(mnt, 1005); err != nil {
				t.Fatalf("SetProjectID: %v", err)
			}

			capacity, err := quota.GetCapacity(mnt)
			if err != nil {
				t.Fatalf("GetCapacity: %v", err)
			}
			bs := capacity.BlockBytes
			if bs == 0 {
				t.Fatalf("GetCapacity reported BlockBytes 0; the quantum is unknowable " +
					"and internal/node/agent's rounding has nothing to round to")
			}
			if blockSize > 0 && bs != uint64(blockSize) {
				t.Fatalf("f_bsize = %d, want the %d this filesystem was built with -- "+
					"without that this subtest is a duplicate of the other one", bs, blockSize)
			}

			// Aligned, one under a boundary, one over, a decimal-suffix
			// request ("100M"), and a sub-block value. Every one is
			// checked against the SAME formula internal/node/agent applies.
			for _, want := range []uint64{
				bs, bs * 4, bs - 1, bs + 1, 100000000, 400,
			} {
				if err := quota.SetLimits(mnt, 1005, want, 8192); err != nil {
					t.Fatalf("SetLimits(%d): %v", want, err)
				}
				u, err := quota.GetUsage(mnt, 1005)
				if err != nil {
					t.Fatalf("GetUsage: %v", err)
				}
				expected := ((want + bs - 1) / bs) * bs
				if u.BlockLimit != expected {
					t.Errorf("wrote bhard=%d on a %d-block filesystem, read back %d, want "+
						"ceil(%d/%d)*%d = %d. internal/node/agent/provision.go rounds with exactly "+
						"this formula before comparing, so a mismatch here means "+
						"alreadyInForce is wrong in production",
						want, bs, u.BlockLimit, want, bs, bs, expected)
				}
				if u.BlockLimit < want {
					t.Errorf("BlockLimit = %d is BELOW the %d requested; rounding must "+
						"never go down", u.BlockLimit, want)
				}
			}

			// And the consequence that matters, stated directly: a
			// decimal-suffix request does NOT come back as itself.
			if err := quota.SetLimits(mnt, 1005, 100000000, 8192); err != nil {
				t.Fatalf("SetLimits: %v", err)
			}
			u, _ := quota.GetUsage(mnt, 1005)
			if u.BlockLimit == 100000000 {
				t.Fatalf("a request of 100000000 bytes came back exactly on a %d-block "+
					"filesystem. If the kernel has started preserving the requested "+
					"value, internal/node/agent's rounding is now a no-op and this test should be "+
					"replaced by one asserting identity", bs)
			}
			t.Logf("f_bsize=%d: requested 100000000, kernel holds %d", bs, u.BlockLimit)
		})
	}
}

func TestSetLimitsZeroMeansUnlimited(t *testing.T) {
	mnt, _ := setupProject(t, 1003)

	if err := quota.SetLimits(mnt, 1003, 8<<20, 100); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetLimits(mnt, 1003, 0, 0); err != nil {
		t.Fatalf("clearing limits: %v", err)
	}

	u, _ := quota.GetUsage(mnt, 1003)
	if u.BlockLimit != 0 || u.InodeLimit != 0 {
		t.Errorf("limits = %d/%d, want 0/0", u.BlockLimit, u.InodeLimit)
	}
}

// A project nothing was ever charged to has no quota record, which callers must
// be able to tell from a filesystem they could not ask.
func TestGetUsageTellsAMissingRecordFromAMissingFilesystem(t *testing.T) {
	mnt, dir := setupProject(t, 1006)

	// Far from 1006, and so in a block of the quota file that does not exist.
	if u, err := quota.GetUsage(mnt, 900000); !errors.Is(err, quota.ErrNoQuotaRecord) {
		t.Errorf("GetUsage on an unused project = %+v, %v, want ErrNoQuotaRecord", u, err)
	}
	// Right next to it, where the block does exist.
	if u, err := quota.GetUsage(mnt, 1007); !errors.Is(err, quota.ErrNoQuotaRecord) {
		t.Errorf("GetUsage on an unused neighbour = %+v, %v, want ErrNoQuotaRecord", u, err)
	}
	// An empty stamped directory is one inode.
	if u, err := quota.GetUsage(mnt, 1006); err != nil || u.InodeCount != 1 {
		t.Errorf("GetUsage on the empty stamped directory %s = %+v, %v, want one inode", dir, u, err)
	}
	if _, err := quota.GetUsage(filepath.Join(mnt, "missing"), 1006); err == nil || errors.Is(err, quota.ErrNoQuotaRecord) {
		t.Errorf("GetUsage under a missing path = %v, want an error that is not ErrNoQuotaRecord", err)
	}
}
