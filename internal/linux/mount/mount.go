// SPDX-License-Identifier: Apache-2.0

// Package mount provides the kernel-backed bind mounts used by the CSI node service.
package mount

import (
	"errors"
	"syscall"
)

// Mounter is the node service's view of the kernel's mount table.
type Mounter interface {
	// Mount bind-mounts source at target.
	Mount(source, target string, readOnly bool) error

	// Unmount detaches whatever is mounted at target.
	Unmount(target string) error

	// IsMountPoint reports whether target is itself the root of a mount.
	// A path that does not exist is not a mount point and is not an
	// error — an unpublish of an already-cleaned target must succeed. Any
	// error means it cannot tell; see IsCorrupted.
	IsMountPoint(target string) (bool, error)
}

// IsCorrupted reports whether an error from IsMountPoint is what the kernel
// answers about a mount whose filesystem no longer works, such as an XFS that
// shut down when its disk failed. Kubelet's mount-utils goes by the same kind of
// list before it unmounts a path it cannot stat.
//
// It is grounds for trying to unmount, which needs nothing from the filesystem
// and fails on a path that is not a mount. It is not grounds for taking the
// path to be mounted, or not mounted: the failing filesystem can also be the
// one underneath the path.
func IsCorrupted(err error) bool {
	for _, errno := range []syscall.Errno{
		syscall.EIO, syscall.ESTALE, syscall.ENOTCONN, syscall.EHOSTDOWN, syscall.EACCES,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}
