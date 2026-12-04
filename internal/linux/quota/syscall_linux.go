// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// SYS_quotactl_fd, added in Linux 5.14. New syscalls share one number across
// architectures via the asm-generic table, so this is correct on both amd64
// and arm64 — TestQuotactlFdReachesKernel proves it rather than assuming.
const sysQuotactlFd = 443

// Quota types, from <linux/quota.h>.
const (
	usrQuota = 0
	grpQuota = 1
	prjQuota = 2
)

// XFS quota commands, from <linux/dqblk_xfs.h>. XQM_CMD(x) == ('X'<<8)+x.
const (
	qXGetQuota = 0x5803
	qXSetQLim  = 0x5804
	qXGetQStat = 0x5805
)

// fs_disk_quota field mask bits — which fields of a set operation are live.
const (
	fsDQISoft = 1 << 0
	fsDQIHard = 1 << 1
	fsDQBSoft = 1 << 2
	fsDQBHard = 1 << 3
)

// fs_quota_stat qs_flags bits. Accounting and enforcement are independent, and the
// distinction matters operationally: a pool can account without enforcing.
const (
	xfsQuotaPDQAcct = 1 << 4
	xfsQuotaPDQEnfd = 1 << 5
)

// XFS quota block counts are always in 512-byte units regardless of the
// filesystem's block size.
const quotaBlockSize = 512

const (
	sizeofFsDiskQuota = 112
	sizeofFsQuotaStat = 80
)

// fsDiskQuota mirrors struct fs_disk_quota from <linux/dqblk_xfs.h>.
// All fields are fixed-width and the struct is naturally aligned, so the
// layout is identical on amd64 and arm64.
type fsDiskQuota struct {
	Version      int8
	Flags        int8
	FieldMask    uint16
	ID           uint32
	BlkHardlimit uint64
	BlkSoftlimit uint64
	InoHardlimit uint64
	InoSoftlimit uint64
	Bcount       uint64
	Icount       uint64
	ITimer       int32
	BTimer       int32
	IWarns       uint16
	BWarns       uint16
	ITimerHi     int8
	BTimerHi     int8
	RTBTimerHi   int8
	Padding2     int8
	RTBHardlimit uint64
	RTBSoftlimit uint64
	RTBCount     uint64
	RTBTimer     int32
	RTBWarns     uint16
	Padding3     int16
	Padding4     [8]byte
}

// fsQfilestat mirrors fs_qfilestat_t. Trailing padding to 24 bytes is
// implicit from the uint64 alignment of the enclosing struct.
type fsQfilestat struct {
	Ino      uint64
	Nblks    uint64
	Nextents uint32
	_        uint32
}

// fsQuotaStat mirrors struct fs_quota_stat. Only Flags is used — it carries
// the PDQ_ACCT and PDQ_ENFD bits we probe for.
type fsQuotaStat struct {
	Version      int8
	_            uint8
	Flags        uint16
	Pad          int8
	_            [3]uint8
	Uquota       fsQfilestat
	Gquota       fsQfilestat
	IncoreDqs    uint32
	BTimelimit   int32
	ITimelimit   int32
	RTBTimelimit int32
	BWarnlimit   uint16
	IWarnlimit   uint16
	_            [4]byte
}

// qcmd encodes a quotactl command and quota type into the single argument
// the syscall takes: QCMD(cmd, type) from <linux/quota.h>.
func qcmd(cmd, typ int) uintptr {
	const subCmdShift = 8
	const subCmdMask = 0x00ff
	return uintptr(cmd)<<subCmdShift | uintptr(typ)&subCmdMask
}

// _IOC field widths, from <asm-generic/ioctl.h>. This encoding is shared by
// every architecture we target (amd64, arm64); the handful of arches that
// differ (mips, sparc, powerpc — not our targets) use different shifts.
const (
	iocNRShift   = 0
	iocTypeShift = 8
	iocSizeShift = 16
	iocDirShift  = 30

	iocRead  = 2
	iocWrite = 1
)

// ioc replicates the kernel's _IOC(dir,type,nr,size) macro. Request numbers
// aren't documented as plain literals anywhere reachable from Go, so we
// derive them here rather than hardcode the result — TestFsxattrIoctlEncoding
// cross-checks the derivation against known-correct literals, which catches
// both a bad encoding and a wrong struct size (the size is baked into the
// request number).
func ioc(dir, typ, nr, size uintptr) uintptr {
	return dir<<iocDirShift | size<<iocSizeShift | typ<<iocTypeShift | nr<<iocNRShift
}

const (
	sizeofFsxattr = 28

	// FS_XFLAG_PROJINHERIT, from <linux/fs.h>. Set on a directory, it makes
	// entries created inside inherit the directory's project ID.
	fsXFlagProjInherit = 0x00000200
)

// fsIocFsGetXattr and fsIocFsSetXattr are FS_IOC_FSGETXATTR/FS_IOC_FSSETXATTR
// from <linux/fs.h>: XFS_IOC_FSGETXATTR('X', 31) and..._FSSETXATTR('X', 32),
// sized for struct fsxattr. golang.org/x/sys/unix has no wrapper for either
// as of the version pinned in go.mod, so we derive the request numbers
// ourselves instead of hand-guessing a hardcoded value.
var (
	fsIocFsGetXattr = ioc(iocRead, 'X', 31, sizeofFsxattr)
	fsIocFsSetXattr = ioc(iocWrite, 'X', 32, sizeofFsxattr)
)

// fsxattr mirrors struct fsxattr from <linux/fs.h>: five uint32 fields
// followed by 8 bytes of kernel-reserved padding, 28 bytes total. Layout is
// identical on amd64 and arm64.
type fsxattr struct {
	Xflags     uint32
	Extsize    uint32
	Nextents   uint32
	Projid     uint32
	Cowextsize uint32
	Pad        [8]byte
}

const sizeofXfsFsopGeom = 256

// xfsIocFsGeometry is XFS_IOC_FSGEOMETRY, from <xfs/xfs_fs.h>, in the form the kernel
// has had since 5.2.
var xfsIocFsGeometry = ioc(iocRead, 'X', 126, sizeofXfsFsopGeom)

// xfsFsopGeom mirrors struct xfs_fsop_geom. Only the leading fields are named: what
// follows them is unused here, and the kernel fills the whole struct.
type xfsFsopGeom struct {
	BlockSize  uint32
	RTExtSize  uint32
	AGBlocks   uint32
	AGCount    uint32
	LogBlocks  uint32
	SectSize   uint32
	InodeSize  uint32
	IMaxPct    uint32
	DataBlocks uint64
	_          [216]byte
}

// getGeometry reads the geometry an XFS was made with, or last grown to.
func getGeometry(fd int) (*xfsFsopGeom, error) {
	var geom xfsFsopGeom
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), xfsIocFsGeometry, uintptr(unsafe.Pointer(&geom)))
	if errno != 0 {
		return nil, errno
	}
	return &geom, nil
}

// maxInodes is how many inodes the filesystem can hold: what fits into the share of it
// that imaxpct allows inodes to take. Zero means no such limit, so everything counts.
func (g *xfsFsopGeom) maxInodes() uint64 {
	if g.InodeSize == 0 {
		return 0
	}
	blocks := g.DataBlocks
	if g.IMaxPct != 0 {
		blocks = blocks * uint64(g.IMaxPct) / 100
	}
	return blocks * uint64(g.BlockSize/g.InodeSize)
}

// getFsxattr issues FS_IOC_FSGETXATTR on fd, returning the extended
// attributes the kernel currently has recorded — project ID, PROJINHERIT
// and friends.
func getFsxattr(fd int) (*fsxattr, error) {
	var attr fsxattr
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocFsGetXattr, uintptr(unsafe.Pointer(&attr)))
	if errno != 0 {
		return nil, errno
	}
	return &attr, nil
}

// setFsxattr issues FS_IOC_FSSETXATTR on fd, writing back an fsxattr
// previously obtained from getFsxattr (with any fields the caller wants
// changed).
func setFsxattr(fd int, a *fsxattr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), fsIocFsSetXattr, uintptr(unsafe.Pointer(a)))
	if errno != 0 {
		return errno
	}
	return nil
}

// quotactlFd invokes quotactl_fd(2), which identifies the filesystem by an
// open file descriptor rather than a block device path. That is the whole
// reason for the 5.14 kernel floor: a container would otherwise need the
// device node exposed and would have to map path to device itself.
func quotactlFd(fd int, cmd uintptr, id uint32, addr unsafe.Pointer) error {
	_, _, errno := unix.Syscall6(
		sysQuotactlFd,
		uintptr(fd),
		cmd,
		uintptr(id),
		uintptr(addr),
		0, 0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}
