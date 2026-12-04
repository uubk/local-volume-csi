// SPDX-License-Identifier: Apache-2.0

//go:build linux

// These tests assert unix.ENOSPC, not unix.EDQUOT, when an XFS project
// quota hard limit is exceeded. This was measured, not assumed: XFS project
// quotas implement directory-tree quota semantics, and the kernel reports an
// exhausted project the same way it reports a genuinely full filesystem —
// ENOSPC.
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

// assertFilesystemNotFull fails the test unless the filesystem at mnt still
// has at least half its total space free. That margin rules out "the
// loopback image genuinely filled up" as the explanation for an ENOSPC,
// leaving the project quota as the only explanation for the write failure.
func assertFilesystemNotFull(t *testing.T, mnt string) {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(mnt, &st); err != nil {
		t.Fatalf("statfs %s: %v", mnt, err)
	}
	total := st.Blocks * uint64(st.Bsize)
	avail := st.Bavail * uint64(st.Bsize)
	if avail < total/2 {
		t.Errorf("filesystem free space is %d bytes of %d total (want at least half free); "+
			"the write failure looks like a full disk, not a tripped quota", avail, total)
	}
}

func TestBlockLimitIsEnforced(t *testing.T) {
	mnt, dir := setupProject(t, 2001)
	if err := quota.SetLimits(mnt, 2001, 4<<20, 0); err != nil { // 4 MiB
		t.Fatal(err)
	}

	// Writing well past the limit must fail with ENOSPC — see package doc
	// for why this is ENOSPC and not EDQUOT for XFS project quotas.
	chunk := make([]byte, 1<<20)
	var lastErr error
	for i := 0; i < 16; i++ {
		p := filepath.Join(dir, fmt.Sprintf("chunk-%02d", i))
		if err := os.WriteFile(p, chunk, 0o600); err != nil {
			lastErr = err
			break
		}
	}
	if !errors.Is(lastErr, unix.ENOSPC) {
		t.Fatalf("got %v, want ENOSPC once the block limit was exceeded", lastErr)
	}

	// And the filesystem itself must still have plenty of room — proving
	// the 4 MiB project quota tripped, not the 512 MiB loopback image.
	assertFilesystemNotFull(t, mnt)
}

// The inode limit must bite independently. A volume full of tiny files can
// exhaust a filesystem without approaching its byte quota, because inode
// chunks are tracked as d_icount and never as d_bcount.
func TestInodeLimitIsEnforcedIndependentlyOfBlocks(t *testing.T) {
	mnt, dir := setupProject(t, 2002)
	// Generous block limit, tight inode limit.
	if err := quota.SetLimits(mnt, 2002, 128<<20, 50); err != nil {
		t.Fatal(err)
	}

	var lastErr error
	for i := 0; i < 200; i++ {
		p := filepath.Join(dir, fmt.Sprintf("tiny-%03d", i))
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			lastErr = err
			break
		}
	}
	if !errors.Is(lastErr, unix.ENOSPC) {
		t.Fatalf("got %v, want ENOSPC once the inode limit was exceeded", lastErr)
	}

	// And the block quota must be nowhere near exhausted — proving the two
	// limits are genuinely independent.
	u, err := quota.GetUsage(mnt, 2002)
	if err != nil {
		t.Fatal(err)
	}
	if u.BlockBytes > u.BlockLimit/2 {
		t.Errorf("block usage %d is over half the limit %d; test is not isolating inodes",
			u.BlockBytes, u.BlockLimit)
	}

	// And the filesystem itself must still have plenty of room — proving
	// the inode quota tripped, not the 512 MiB loopback image filling up.
	assertFilesystemNotFull(t, mnt)
}

// Under pqnoenforce, limits are recorded but not applied. This is the state
// the driver must refuse to start in — proving the difference
// is real is what justifies treating it as a hard error.
func TestLimitsAreNotEnforcedUnderNoEnforce(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, NoEnforce: true})
	dir := filepath.Join(mnt, "vol")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetProjectID(dir, 2003); err != nil {
		t.Fatal(err)
	}
	if err := quota.SetLimits(mnt, 2003, 1<<20, 0); err != nil { // 1 MiB
		t.Fatal(err)
	}

	// 8 MiB against a 1 MiB limit, and it succeeds because nothing enforces.
	chunk := make([]byte, 1<<20)
	for i := 0; i < 8; i++ {
		p := filepath.Join(dir, fmt.Sprintf("chunk-%02d", i))
		if err := os.WriteFile(p, chunk, 0o600); err != nil {
			t.Fatalf("write %d should succeed under pqnoenforce, got %v", i, err)
		}
	}
}
