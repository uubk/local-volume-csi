// SPDX-License-Identifier: Apache-2.0

//go:build linux

package mount_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// newMounter returns the real mounter, skipping unless this process can
// actually mount things.
func newMounter(t *testing.T) mount.Mounter {
	t.Helper()
	testutil.RequireRoot(t)

	m, err := mount.NewMounter()
	if err != nil {
		t.Fatalf("NewMounter: %v", err)
	}
	return m
}

// bindFixture creates a source directory holding one file and an empty
// target, both inside ONE temporary directory — which is what puts them
// on the same filesystem, and is load-bearing for
// TestIsMountPointSeesABindMountWithinOneFilesystem below.
func bindFixture(t *testing.T) (source, target string) {
	t.Helper()

	root := t.TempDir()
	source = filepath.Join(root, "source")
	target = filepath.Join(root, "target")

	for _, dir := range []string{source, target} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "data"), []byte("payload"), 0o644); err != nil {
		t.Fatalf("seeding the source: %v", err)
	}
	return source, target
}

func TestBindMountMakesTheSourceVisibleAtTheTarget(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })

	got, err := os.ReadFile(filepath.Join(target, "data"))
	if err != nil {
		t.Fatalf("reading through the bind mount: %v", err)
	}
	if string(got) != "payload" {
		t.Fatalf("read %q through the mount, want %q", got, "payload")
	}

	// A writable publish must actually be writable: this is the negative
	// half of the read-only test below, and without it an
	// implementation that always remounts read-only passes that one.
	if err := os.WriteFile(filepath.Join(target, "written"), []byte("x"), 0o644); err != nil {
		t.Fatalf("writing through a read-write bind mount: %v", err)
	}
}

// TestIsMountPointSeesABindMountWithinOneFilesystem is the discriminating
// test for the stacking rule.
func TestIsMountPointSeesABindMountWithinOneFilesystem(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	switch mounted, err := m.IsMountPoint(target); {
	case err != nil:
		t.Fatalf("IsMountPoint on a plain directory: %v", err)
	case mounted:
		t.Fatal("IsMountPoint reported a plain directory as a mount point")
	}

	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })

	mounted, err := m.IsMountPoint(target)
	if err != nil {
		t.Fatalf("IsMountPoint on a bind mount: %v", err)
	}
	if !mounted {
		t.Fatal("IsMountPoint missed a bind mount whose source and target share a " +
			"filesystem; a kubelet retry would stack a second mount")
	}

	byDev, err := testutil.IsMountPoint(target)
	if err != nil {
		t.Fatalf("testutil.IsMountPoint: %v", err)
	}
	if byDev {
		t.Fatal("the st_dev-against-parent rule also detected this mount, so this " +
			"fixture does not discriminate the two implementations — the source and " +
			"target must genuinely share a filesystem for this test to mean anything")
	}
}

func TestIsMountPointOnAMissingPathIsNotAnError(t *testing.T) {
	m := newMounter(t)

	// NodeUnpublishVolume is idempotent and kubelet retries it, so the
	// second call arrives at a target that has already been removed.
	// Reporting an error there would fail an unpublish that has already
	// succeeded.
	mounted, err := m.IsMountPoint(filepath.Join(t.TempDir(), "never-existed"))
	if err != nil {
		t.Fatalf("IsMountPoint on a missing path: %v", err)
	}
	if mounted {
		t.Fatal("IsMountPoint reported a missing path as a mount point")
	}
}

func TestReadOnlyBindMountRefusesWrites(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	if err := m.Mount(source, target, true); err != nil {
		t.Fatalf("Mount read-only: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })

	// The wrong implementation this catches is a single mount(2) call
	// with MS_BIND|MS_RDONLY. It returns success and produces a WRITABLE
	// mount, because the initial bind ignores MS_RDONLY and inherits the
	// source's flags — so nothing fails and the pod quietly gets write
	// access it asked not to have.
	if err := os.WriteFile(filepath.Join(target, "written"), []byte("x"), 0o644); err == nil {
		t.Fatal("wrote through a read-only bind mount; MS_RDONLY is ignored on the " +
			"initial MS_BIND call and only takes on an MS_REMOUNT pass")
	}

	// Reading must still work, or "read-only" has been implemented as
	// "unusable".
	if _, err := os.ReadFile(filepath.Join(target, "data")); err != nil {
		t.Fatalf("reading through a read-only bind mount: %v", err)
	}
}

func TestUnmountDetachesAndLeavesTheSourceIntact(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	if err := m.Unmount(target); err != nil {
		t.Fatalf("Unmount: %v", err)
	}

	switch mounted, err := m.IsMountPoint(target); {
	case err != nil:
		t.Fatalf("IsMountPoint after Unmount: %v", err)
	case mounted:
		t.Fatal("target is still a mount point after Unmount")
	}

	if entries, err := os.ReadDir(target); err != nil {
		t.Fatalf("reading the target after Unmount: %v", err)
	} else if len(entries) != 0 {
		t.Fatalf("target holds %d entries after Unmount, want 0 — the mount is still live", len(entries))
	}

	// The source keeps its data. Unmounting is not deleting, and spec
	// NodeUnpublishVolume never deletes data.
	if _, err := os.ReadFile(filepath.Join(source, "data")); err != nil {
		t.Fatalf("the source lost its data across an unmount: %v", err)
	}
}

func TestUnmountOfAPlainDirectoryIsAnError(t *testing.T) {
	m := newMounter(t)
	_, target := bindFixture(t)

	// Swallowing EINVAL here would make "unmounted successfully"
	// indistinguishable from "this was never the mount I thought it
	// was", which is the state NodeUnpublishVolume's bounded loop exists
	// to tell apart before it removes the directory.
	if err := m.Unmount(target); err == nil {
		t.Fatal("Unmount succeeded on a directory that is not a mount point")
	}
}

// TestUnmountFailsWhileAnOpenFileKeepsTheMountBusy is the fixture that
// catches a lazy unmount (MNT_DETACH): an fd opened THROUGH THE TARGET
// keeps the bind mount busy, so a plain umount(2) must fail with the
// mount still live, and a caller that swapped in MNT_DETACH would instead
// get success while the fd -- and the mount -- stay live underneath it.
// That distinction matters because NodeUnpublishVolume removes the
// target directory immediately after Unmount returns; an unmount that
// reports success while the mount is still live is exactly the case spec
// must fail rather than let the caller proceed.
func TestUnmountFailsWhileAnOpenFileKeepsTheMountBusy(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })

	f, err := os.Open(filepath.Join(target, "data"))
	if err != nil {
		t.Fatalf("opening through the target: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	if err := m.Unmount(target); err == nil {
		t.Fatal("Unmount succeeded while an open file handle through the target kept the mount busy")
	}

	// This is the half that catches MNT_DETACH: a lazy unmount returns
	// nil AND immediately stops reporting the mount, even though the fd
	// opened above can still read straight through it.
	mounted, err := m.IsMountPoint(target)
	if err != nil {
		t.Fatalf("IsMountPoint after a refused unmount: %v", err)
	}
	if !mounted {
		t.Fatal("target is no longer reported as a mount point after Unmount returned an error")
	}

	if err := f.Close(); err != nil {
		t.Fatalf("closing the held-open file: %v", err)
	}

	// The control: with the fd released, the same target unmounts
	// cleanly, which shows the failure above came from the open fd and
	// not from a broken fixture.
	if err := m.Unmount(target); err != nil {
		t.Fatalf("Unmount after releasing the file handle: %v", err)
	}
}

func TestRmdirOnAStillMountedTargetFailsRatherThanDeletingTheSource(t *testing.T) {
	m := newMounter(t)
	source, target := bindFixture(t)

	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })

	if err := os.Remove(target); err == nil {
		t.Fatal("os.Remove succeeded on a live mount point")
	}
	if _, err := os.ReadFile(filepath.Join(source, "data")); err != nil {
		t.Fatalf("the source lost its data to a failed rmdir: %v", err)
	}
}

// The error a dead XFS gives has to be the one unpublish goes by, and umount(2)
// has to work where statx does not.
func TestAMountWhoseFilesystemShutDownIsCorruptedAndStillUnmounts(t *testing.T) {
	m := newMounter(t)
	fs := testutil.NewFS(t, testutil.Options{})
	source, target := filepath.Join(fs, "source"), filepath.Join(t.TempDir(), "target")
	for _, dir := range []string{source, target} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Mount(source, target, false); err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = m.Unmount(target) })
	testutil.Shutdown(t, fs)

	if mounted, err := m.IsMountPoint(target); !mount.IsCorrupted(err) {
		t.Fatalf("IsMountPoint = %v, %v, want an error IsCorrupted recognises", mounted, err)
	}
	if err := m.Unmount(target); err != nil {
		t.Fatalf("Unmount: %v", err)
	}
	if mounted, err := m.IsMountPoint(target); err != nil || mounted {
		t.Fatalf("IsMountPoint after the unmount = %v, %v, want a plain directory", mounted, err)
	}
}
