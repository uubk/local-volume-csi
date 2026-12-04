// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"os"
	"testing"
	"unsafe"

	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

// Struct layouts are fixed by the kernel ABI. If these fail, every quota
// operation silently reads or writes the wrong fields.
func TestStructSizesMatchKernelABI(t *testing.T) {
	if got := unsafe.Sizeof(fsDiskQuota{}); got != sizeofFsDiskQuota {
		t.Errorf("fsDiskQuota is %d bytes, kernel expects %d", got, sizeofFsDiskQuota)
	}
	if got := unsafe.Sizeof(fsQuotaStat{}); got != sizeofFsQuotaStat {
		t.Errorf("fsQuotaStat is %d bytes, kernel expects %d", got, sizeofFsQuotaStat)
	}
	if got := unsafe.Sizeof(fsxattr{}); got != sizeofFsxattr {
		t.Errorf("fsxattr is %d bytes, kernel expects %d", got, sizeofFsxattr)
	}
}

// The derived ioctl request numbers must match the kernel's actual
// FS_IOC_FSGETXATTR/FS_IOC_FSSETXATTR values. This is the important check:
// the payload size is encoded inside the request number itself, so a wrong
// fsxattr size or a bad _IOC derivation shows up here even though
// TestStructSizesMatchKernelABI passed.
func TestFsxattrIoctlEncoding(t *testing.T) {
	if got, want := fsIocFsGetXattr, uintptr(0x801C581F); got != want {
		t.Errorf("fsIocFsGetXattr = %#x, want %#x", got, want)
	}
	if got, want := fsIocFsSetXattr, uintptr(0x401C5820); got != want {
		t.Errorf("fsIocFsSetXattr = %#x, want %#x", got, want)
	}
}

func TestQcmdEncoding(t *testing.T) {
	if got, want := qcmd(qXGetQuota, prjQuota), uintptr(0x580302); got != want {
		t.Errorf("qcmd = %#x, want %#x", got, want)
	}
}

// Proves SYS_quotactl_fd is the right number on this architecture and that
// the kernel accepts our call shape. This is the architecture check.
func TestQuotactlFdReachesKernel(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	f, err := os.Open(mnt)
	if err != nil {
		t.Fatalf("open mount: %v", err)
	}
	// Read-only handle on the mount point, opened solely to give quotactl_fd
	// an fd; a failing Close here cannot lose data.
	defer func() { _ = f.Close() }()

	var stat fsQuotaStat
	err = quotactlFd(int(f.Fd()), qcmd(qXGetQStat, prjQuota), 0, unsafe.Pointer(&stat))
	if err != nil {
		t.Fatalf("quotactl_fd(Q_XGETQSTAT): %v", err)
	}
	if stat.Version == 0 {
		t.Errorf("qs_version is 0; kernel did not populate the struct")
	}
}

func TestXfsFsopGeomLayout(t *testing.T) {
	if got := unsafe.Sizeof(xfsFsopGeom{}); got != sizeofXfsFsopGeom {
		t.Errorf("sizeof(xfsFsopGeom) = %d, want %d", got, sizeofXfsFsopGeom)
	}
	// XFS_IOC_FSGEOMETRY as <xfs/xfs_fs.h> defines it.
	if xfsIocFsGeometry != 0x8100587e {
		t.Errorf("XFS_IOC_FSGEOMETRY = %#x, want 0x8100587e", xfsIocFsGeometry)
	}
}
