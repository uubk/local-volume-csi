// SPDX-License-Identifier: Apache-2.0

//go:build linux

package mount

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

type realMounter struct{}

// NewMounter returns the real, kernel-backed implementation.
func NewMounter() (Mounter, error) { return realMounter{}, nil }

func (realMounter) Mount(source, target string, readOnly bool) error {
	if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind mounting %s at %s: %w", source, target, err)
	}
	if !readOnly {
		return nil
	}

	// MS_RDONLY is IGNORED on the initial MS_BIND call: the new mount
	// inherits the source's flags, so mount(2) with MS_BIND|MS_RDONLY
	// returns SUCCESS and produces a writable bind mount. The read-only
	// flag only takes on a second, MS_REMOUNT pass.
	const remount = unix.MS_BIND | unix.MS_REMOUNT | unix.MS_RDONLY
	if err := unix.Mount("", target, "", remount, ""); err != nil {
		// Leave nothing half-done. A writable mount at a target the
		// caller asked to be read-only is worse than no mount at all,
		// so the failed remount takes the bind mount with it.
		if uerr := unix.Unmount(target, 0); uerr != nil {
			return fmt.Errorf("remounting %s read-only: %w (and unmounting it again failed: %v)",
				target, err, uerr)
		}
		return fmt.Errorf("remounting %s read-only: %w", target, err)
	}
	return nil
}

func (realMounter) Unmount(target string) error {
	// Unpublish removes the directory next; a busy mount must fail rather than detach lazily.
	if err := unix.Unmount(target, 0); err != nil {
		return fmt.Errorf("unmounting %s: %w", target, err)
	}
	return nil
}

// IsMountPoint asks statx whether target is a mount root.
func (realMounter) IsMountPoint(target string) (bool, error) {
	var st unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, target, unix.AT_STATX_SYNC_AS_STAT, unix.STATX_BASIC_STATS, &st)
	switch {
	case os.IsNotExist(err):
		// Not an error: an unpublish whose target is already gone has
		// already succeeded.
		return false, nil
	case err != nil:
		return false, fmt.Errorf("statx %s: %w", target, err)
	}

	if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false, fmt.Errorf(
			"this kernel does not report STATX_ATTR_MOUNT_ROOT for %s, so mount-point "+
				"detection would be unreliable and a publish retry could stack mounts "+
				"; Linux 5.8 or newer is required, and this driver already sets "+
				"a floor of 5.14 for quotactl_fd", target)
	}
	return st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}
