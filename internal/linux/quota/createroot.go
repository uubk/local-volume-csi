// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// CreatePoolRoot creates a missing pool root as 0700 root:root, but only when
// its parent directory is the root of a mounted XFS filesystem with project
// quota accounting and enforcement on.
//
// The mount-point requirement is the guard against the usual reason a pool
// root is missing: its filesystem did not mount. The parent is then an
// ordinary directory on the filesystem underneath, which may itself be XFS
// with project quotas (an XFS root mounted with pquota), so the quota checks
// alone would pass and the pool would land on the wrong disk.
//
// Every check and the create go through one file descriptor on the parent, so
// a mount or unmount between them cannot redirect the create. An existing
// path is left alone and reported as success; the caller inspects it next.
// A refusal wraps ErrPathMissing with the condition that failed.
func CreatePoolRoot(path string) error {
	path = filepath.Clean(path)
	parent, leaf := filepath.Dir(path), filepath.Base(path)
	if parent == path {
		return refuseCreate(path, "it has no parent directory", "point the pool at a subdirectory")
	}

	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT):
		return refuseCreate(path, fmt.Sprintf("its parent %s does not exist", parent),
			fmt.Sprintf("mount the pool's XFS filesystem at %s", parent))
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return refuseCreate(path, fmt.Sprintf("its parent %s is not a directory", parent),
			fmt.Sprintf("mount the pool's XFS filesystem at %s", parent))
	case err != nil:
		return fmt.Errorf("open %s: %w", parent, err)
	}
	defer func() { _ = unix.Close(fd) }()

	switch why, err := checkParentMount(fd, parent); {
	case err != nil:
		return err
	case why != "":
		return refuseCreate(path, why, "mount the pool's XFS filesystem at "+parent+
			" with -o prjquota, or create "+path+" yourself as 0700 root:root")
	}

	switch err := unix.Mkdirat(fd, leaf, 0o700); {
	case errors.Is(err, unix.EEXIST):
		return nil
	case err != nil:
		return fmt.Errorf("mkdir %s: %w", path, err)
	}

	// mkdir applies the umask, so set the mode explicitly, and chmod after
	// chown because chown may clear mode bits.
	dfd, err := unix.Openat(fd, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = unix.Close(dfd) }()
	if err := unix.Fchown(dfd, 0, 0); err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}
	if err := unix.Fchmod(dfd, 0o700); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// checkParentMount explains why the directory fd refers to is not the root of
// a mount that can back a pool, or returns "" when it is.
func checkParentMount(fd int, parent string) (why string, err error) {
	var stx unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_STATX_SYNC_AS_STAT,
		unix.STATX_BASIC_STATS, &stx); err != nil {
		return "", fmt.Errorf("statx %s: %w", parent, err)
	}
	if stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return "the kernel does not report whether " + parent + " is a mount point", nil
	}
	if stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return "its parent " + parent + " is not a mount point", nil
	}

	var sfs unix.Statfs_t
	if err := unix.Fstatfs(fd, &sfs); err != nil {
		return "", fmt.Errorf("statfs %s: %w", parent, err)
	}
	if sfs.Type != unix.XFS_SUPER_MAGIC {
		return "the filesystem mounted at " + parent + " is not XFS", nil
	}

	accounting, enforcement, err := projectQuotaState(fd)
	if err != nil {
		return "", fmt.Errorf("%s: %w", parent, err)
	}
	if !accounting || !enforcement {
		return "project quota accounting and enforcement are not both on for " + parent, nil
	}
	return "", nil
}

func refuseCreate(path, why, remedy string) error {
	return newUnsupported(path, ReasonPoolPathMissing, remedy,
		fmt.Errorf("%w, and the agent did not create it because %s", ErrPathMissing, why))
}
