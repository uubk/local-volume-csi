// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// GetProjectID reads the XFS project ID from a file or directory. Anything else,
// a symlink to one included, is an error.
func GetProjectID(path string) (uint32, error) {
	f, _, err := openInode(path)
	if err != nil {
		return 0, err
	}
	// Read-only handle opened solely to give FS_IOC_FSGETXATTR below an fd;
	// nothing is written through it, so a failing Close here cannot lose data.
	defer func() { _ = f.Close() }()

	attr, err := getFsxattr(int(f.Fd()))
	if err != nil {
		return 0, fmt.Errorf("FS_IOC_FSGETXATTR on %s: %w", path, err)
	}
	return attr.Projid, nil
}

// SetProjectID assigns an XFS project ID to a file or directory, refusing anything
// else exactly as GetProjectID does. On a directory it also sets
// FS_XFLAG_PROJINHERIT, so entries created inside afterwards inherit the ID
// without further work.
func SetProjectID(path string, id uint32) error {
	f, isDir, err := openInode(path)
	if err != nil {
		return err
	}
	// O_RDONLY handle: the inode change below travels through
	// FS_IOC_FSSETXATTR and is committed by that ioctl, not by this Close, so
	// discarding the Close error cannot lose the new project ID.
	defer func() { _ = f.Close() }()

	if err := setProjectID(f, isDir, id); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// openInode opens the file or directory at path itself. O_NOFOLLOW so a symlink is
// never mistaken for its target, O_NONBLOCK so a FIFO cannot hold the caller in
// open(2). Only the final component is guarded: these callers pass volume
// directories, whose parents no workload can write to. The walk, whose paths lie
// inside the volume, opens through openBeneath instead.
func openInode(path string) (f *os.File, isDir bool, err error) {
	f, err = os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close() // read-only; the Stat error is the one worth reporting
		return nil, false, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		_ = f.Close() // read-only, as above
		return nil, false, fmt.Errorf("%s is neither a regular file nor a directory (%s)", path, info.Mode().Type())
	}
	return f, info.IsDir(), nil
}

// setProjectID assigns id to the open file or directory f.
func setProjectID(f *os.File, isDir bool, id uint32) error {
	fd := int(f.Fd())
	attr, err := getFsxattr(fd)
	if err != nil {
		return fmt.Errorf("FS_IOC_FSGETXATTR: %w", err)
	}

	attr.Projid = id
	if isDir {
		attr.Xflags |= fsXFlagProjInherit
	}

	if err := setFsxattr(fd, attr); err != nil {
		return fmt.Errorf("FS_IOC_FSSETXATTR: %w", err)
	}
	// attr is otherwise unreferenced past this point; its address only
	// ever crossed into setFsxattr as a *fsxattr, converted to
	// unsafe.Pointer/uintptr immediately before the syscall there — so
	// without this, the compiler would be free to consider it dead, and
	// therefore collectible, before that syscall completes (same reasoning
	// as the quotactlFd call sites in limits.go).
	runtime.KeepAlive(attr)
	// f's finalizer closes the descriptor the ioctls above used by number.
	runtime.KeepAlive(f)
	return nil
}
