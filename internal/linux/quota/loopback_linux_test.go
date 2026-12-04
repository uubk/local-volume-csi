// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"errors"
	"os"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// TestCheckUsableEnforcesPoolRootMode proves the gate wired into CheckUsable
// reaches a real filesystem, not just the table-driven decision function.
// mkfs.xfs leaves the root inode at 0755 root:root.
func TestCheckUsableEnforcesPoolRootMode(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	// testutil.NewFS does not chmod. Every chmod/chown below is applied
	// to the already-mounted path, i.e. after the mount -- doing it
	// before mounting would land on the mountpoint directory, which the
	// mounted filesystem's root inode then hides.

	t.Run("0755 root:root is refused", func(t *testing.T) {
		if err := os.Chmod(mnt, 0o755); err != nil {
			t.Fatalf("chmod 0755: %v", err)
		}
		err := quota.CheckUsable(mnt)
		if !errors.Is(err, quota.ErrPoolPathInsecureMode) {
			t.Fatalf("CheckUsable on a 0755 pool root: got %v, want ErrPoolPathInsecureMode", err)
		}
	})

	t.Run("0700 root:root is accepted", func(t *testing.T) {
		if err := os.Chmod(mnt, 0o700); err != nil {
			t.Fatalf("chmod 0700: %v", err)
		}
		if err := quota.CheckUsable(mnt); err != nil {
			t.Fatalf("CheckUsable on a 0700 root:root pool root: got %v, want nil", err)
		}
	})

	t.Run("0700 owned by a non-root user is refused", func(t *testing.T) {
		if err := os.Chown(mnt, 1000, 0); err != nil {
			t.Fatalf("chown 1000:0: %v", err)
		}
		err := quota.CheckUsable(mnt)
		if !errors.Is(err, quota.ErrPoolPathInsecureMode) {
			t.Fatalf("CheckUsable on a 0700 uid-1000 pool root: got %v, want ErrPoolPathInsecureMode", err)
		}
	})

	t.Run("0700 root:root restored is accepted again", func(t *testing.T) {
		if err := os.Chown(mnt, 0, 0); err != nil {
			t.Fatalf("chown 0:0: %v", err)
		}
		if err := quota.CheckUsable(mnt); err != nil {
			t.Fatalf("CheckUsable on a restored 0700 root:root pool root: got %v, want nil", err)
		}
	})
}
