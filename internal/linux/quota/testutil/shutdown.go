// SPDX-License-Identifier: Apache-2.0

//go:build linux

package testutil

import (
	"errors"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// xfsIocGoingdown is XFS_IOC_GOINGDOWN from <xfs/xfs_fs.h>:
	// _IOR('X', 125, uint32_t).
	xfsIocGoingdown = 0x8004587d

	// xfsGoingFlagsNoLogFlush is XFS_FSOP_GOING_FLAGS_NOLOGFLUSH: stop without
	// writing anything out, as when the disk goes away.
	xfsGoingFlagsNoLogFlush = 2
)

// Shutdown takes the XFS at mnt down the way a failed disk does. It stays
// mounted and answers nearly everything with EIO until it is unmounted. This is
// what `xfs_io -x -c shutdown` issues.
func Shutdown(t *testing.T, mnt string) {
	t.Helper()
	RequireRoot(t)

	fd, err := unix.Open(mnt, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open %s: %v", mnt, err)
	}
	flags := uint32(xfsGoingFlagsNoLogFlush)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), xfsIocGoingdown, uintptr(unsafe.Pointer(&flags)))
	runtime.KeepAlive(&flags)
	// Closed before anything can fail the test: an open handle would keep the
	// filesystem from being unmounted.
	_ = unix.Close(fd)
	if errno != 0 {
		t.Fatalf("XFS_IOC_GOINGDOWN on %s: %v", mnt, errno)
	}

	var st unix.Stat_t
	if err := unix.Stat(mnt, &st); !errors.Is(err, unix.EIO) {
		t.Fatalf("stat %s after the shutdown = %v, want EIO", mnt, err)
	}
}
