// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Usage reports a project's consumption and its limits. A limit of 0 means
// unlimited.
type Usage struct {
	BlockBytes uint64
	BlockLimit uint64
	InodeCount uint64
	InodeLimit uint64
}

// SetLimits sets the hard block and inode limits for a project. Zero means
// unlimited for either.
func SetLimits(path string, id uint32, blockLimit, inodeLimit uint64) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	// Read-only handle opened solely to give quotactl_fd below an fd; the
	// kernel commits the limits in that syscall, so a failing Close here
	// can lose nothing.
	defer func() { _ = f.Close() }()

	dq := fsDiskQuota{
		Version: 1,
		// prjQuota (2) is QCMD's *type* enum (<linux/quota.h>: USRQUOTA=0,
		// GRPQUOTA=1, PRJQUOTA=2), but fs_disk_quota.d_flags wants the
		// FS_xxx_QUOTA *bit-flags* from <linux/dqblk_xfs.h>
		// (FS_USER_QUOTA=0x1, FS_PROJ_QUOTA=0x2, FS_GROUP_QUOTA=0x4).
		// Reusing prjQuota here works only because PRJQUOTA's enum value
		// (2) and FS_PROJ_QUOTA's bit value (0x2) happen to coincide
		// numerically; USRQUOTA/GRPQUOTA do NOT line up with their FS_*
		// counterparts the same way, so this shortcut would be wrong if
		// this ever grew user/group quota support.
		Flags:     prjQuota,
		ID:        id,
		FieldMask: fsDQBHard | fsDQIHard,
		// XFS counts blocks in 512-byte units regardless of block size.
		// Round UP: a request of e.g.
		BlkHardlimit: (blockLimit + quotaBlockSize - 1) / quotaBlockSize,
		InoHardlimit: inodeLimit,
	}

	if err := quotactlFd(int(f.Fd()), qcmd(qXSetQLim, prjQuota), id, unsafe.Pointer(&dq)); err != nil {
		return fmt.Errorf("quotactl_fd(Q_XSETQLIM) project %d on %s: %w", id, path, err)
	}
	// dq is otherwise unreferenced past this point, and its address was
	// only ever passed onward as unsafe.Pointer (across the quotactlFd
	// call boundary, converted to uintptr only immediately before the
	// syscall there) rather than kept as a live *fsDiskQuota here — so
	// without this, the compiler would be free to consider dq dead, and
	// therefore collectible, before the syscall that reads it completes.
	runtime.KeepAlive(&dq)
	return nil
}

// GetUsage reads a project's consumption and limits. A project without a
// quota record is ErrNoQuotaRecord.
func GetUsage(path string, id uint32) (*Usage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Read-only handle opened solely to give quotactl_fd below an fd; nothing
	// is written through it, so a failing Close here cannot lose data.
	defer func() { _ = f.Close() }()

	var dq fsDiskQuota
	err = quotactlFd(int(f.Fd()), qcmd(qXGetQuota, prjQuota), id, unsafe.Pointer(&dq))
	if errors.Is(err, unix.ENOENT) {
		// Unambiguous here and only here: path is already open, so ENOENT can
		// only be about the project.
		return nil, fmt.Errorf("quotactl_fd(Q_XGETQUOTA) project %d on %s: %w (%w)", id, path, ErrNoQuotaRecord, err)
	}
	if err != nil {
		return nil, fmt.Errorf("quotactl_fd(Q_XGETQUOTA) project %d on %s: %w", id, path, err)
	}
	runtime.KeepAlive(&dq) // see the comment in SetLimits

	return &Usage{
		BlockBytes: dq.Bcount * quotaBlockSize,
		BlockLimit: dq.BlkHardlimit * quotaBlockSize,
		InodeCount: dq.Icount,
		InodeLimit: dq.InoHardlimit,
	}, nil
}
