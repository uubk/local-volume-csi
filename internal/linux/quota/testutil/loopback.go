// SPDX-License-Identifier: Apache-2.0

//go:build linux

package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// Options controls the filesystem a test asks for. The zero value gives a
// 512 MiB XFS with project quota accounting and enforcement enabled.
type Options struct {
	SizeMB         int  // default and floor 512; mkfs.xfs rejects < 300 MB
	Imaxpct        int  // mkfs -i maxpct; 0 = mkfs default
	InodeSizeBytes int  // mkfs -i size; 0 = mkfs default
	NoEnforce      bool // mount pqnoenforce: accounting on, enforcement off
	NoQuota        bool // mount with neither prjquota nor pqnoenforce: accounting off too
	NotXFS         bool // mkfs.ext4 instead — for rejection-path tests

	// BlockSizeBytes is mkfs -b size; 0 = mkfs default (4096 on every
	// tier this project targets). It exists so a test can prove a
	// quantity is f_bsize rather than a 4096 coincidence, which no
	// single-block-size fixture can distinguish.
	BlockSizeBytes int
}

// RequireRoot skips the test unless it can plausibly perform privileged
// filesystem operations. Skipping rather than failing keeps `go test./...`
// green on a developer laptop.
func RequireRoot(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("integration test requires Linux")
	}
	if os.Geteuid() != 0 {
		t.Skip("integration test requires root (run: make test-integration)")
	}
}

// NewFS creates a loopback-backed filesystem, mounts it, and registers
// cleanup. It returns the mount point.
func NewFS(t *testing.T, opts Options) string {
	t.Helper()
	RequireRoot(t)

	// mkfs.xfs refuses filesystems smaller than 300 MB, so 512 is both the
	// default and the floor. A caller asking for less is a bug, not a
	// preference — clamping silently would produce a confusing mkfs failure
	// far from its cause.
	if opts.SizeMB < 512 {
		if opts.SizeMB != 0 {
			t.Fatalf("SizeMB=%d is below the 512 MB floor (mkfs.xfs requires >300 MB)", opts.SizeMB)
		}
		opts.SizeMB = 512
	}

	dir := t.TempDir()
	img := dir + "/fs.img"
	mnt := dir + "/mnt"

	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatalf("mkdir mount point: %v", err)
	}
	if err := truncate(img, int64(opts.SizeMB)<<20); err != nil {
		t.Fatalf("create image: %v", err)
	}

	mkfs := mkfsArgs(img, opts)
	if out, err := exec.Command(mkfs[0], mkfs[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(mkfs, " "), err, out)
	}

	mountOpts := "loop,prjquota"
	fsType := "xfs"
	switch {
	case opts.NotXFS:
		mountOpts, fsType = "loop", "ext4"
	case opts.NoEnforce:
		mountOpts = "loop,pqnoenforce"
	case opts.NoQuota:
		// Neither prjquota nor pqnoenforce: accounting itself is off, not
		// just enforcement. This is the only way to exercise
		// CheckUsable's ErrQuotaAccountingDisabled branch — NoEnforce only
		// ever disables enforcement while leaving accounting on.
		mountOpts = "loop"
	}

	cmd := exec.Command("mount", "-t", fsType, "-o", mountOpts, img, mnt)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mount: %v\n%s", err, out)
	}

	t.Cleanup(func() {
		out, err := exec.Command("umount", mnt).CombinedOutput()
		if err == nil {
			return
		}
		// A plain umount can fail (e.g. something still has the mount
		// busy).
		lazyOut, lazyErr := exec.Command("umount", "-l", mnt).CombinedOutput()
		if lazyErr == nil {
			return
		}
		t.Errorf("umount %s: %v\n%s\numount -l %s: %v\n%s", mnt, err, out, mnt, lazyErr, lazyOut)
	})

	return mnt
}

func mkfsArgs(img string, opts Options) []string {
	if opts.NotXFS {
		return []string{"mkfs.ext4", "-q", "-F", img}
	}
	args := []string{"mkfs.xfs", "-q", "-f"}
	var i []string
	if opts.Imaxpct > 0 {
		i = append(i, "maxpct="+strconv.Itoa(opts.Imaxpct))
	}
	if opts.InodeSizeBytes > 0 {
		i = append(i, "size="+strconv.Itoa(opts.InodeSizeBytes))
	}
	if len(i) > 0 {
		args = append(args, "-i", strings.Join(i, ","))
	}
	if opts.BlockSizeBytes > 0 {
		args = append(args, "-b", "size="+strconv.Itoa(opts.BlockSizeBytes))
	}
	return append(args, img)
}

// truncate creates path and grows it to size. The result is the sparse image
// NewFS hands to mkfs.
//
// The Close error is REPORTED here rather than discarded, which is what makes
// this the one Close in this file that does not get a `_ =`: this is a WRITE
// handle, and the file it creates is about to be mkfs'd into a loopback XFS. A
// Close that fails after a successful Truncate -- a full backing filesystem, an
// I/O error flushing the inode -- would otherwise surface much later as a
// baffling mkfs.xfs failure with nothing naming the cause. The named return is
// what lets the deferred Close report at all, and the `err == nil` guard is
// what keeps it from masking the more specific earlier failure.
func truncate(path string, size int64) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", path, cerr)
		}
	}()
	return f.Truncate(size)
}

// IsMountPoint reports whether path is a mount point, by comparing its
// device number against its parent's.
func IsMountPoint(path string) (bool, error) {
	var self, parent unix.Stat_t
	if err := unix.Stat(path, &self); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	if err := unix.Stat(path+"/..", &parent); err != nil {
		return false, fmt.Errorf("stat parent of %s: %w", path, err)
	}
	return self.Dev != parent.Dev, nil
}
