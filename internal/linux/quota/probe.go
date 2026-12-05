// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Status describes whether a path can back volumes.
type Status struct {
	IsXFS              bool
	AccountingEnabled  bool
	EnforcementEnabled bool
	// FilesystemID is st_dev. Pools sharing a filesystem must be
	// deduplicated by it before capacity is reported.
	FilesystemID uint64
	// Mode, UID and GID are the pool root's own, read from the same
	// stat this function already performs. They are carried rather than
	// checked here because Probe answers "what is this path"; CheckUsable
	// answers "may it back volumes" (the split).
	Mode os.FileMode
	UID  uint32
	GID  uint32
}

// Probe asks the kernel — rather than parsing /proc/mounts, whose option
// strings vary between kernels and can omit state set by other means.
func Probe(path string) (*Status, error) {
	fi, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil, newUnsupported(path, ReasonPoolPathMissing,
			"create the path only after confirming the intended filesystem is mounted",
			ErrPathMissing)
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !fi.IsDir() {
		return nil, newUnsupported(path, ReasonPoolPathNotADirectory,
			"point the pool at a directory", ErrNotADirectory)
	}

	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}

	var sfs unix.Statfs_t
	if err := unix.Statfs(path, &sfs); err != nil {
		return nil, fmt.Errorf("statfs %s: %w", path, err)
	}
	if sfs.Type != unix.XFS_SUPER_MAGIC {
		return nil, newUnsupported(path, ReasonNotXFS,
			"back this pool with an XFS filesystem", ErrNotXFS)
	}

	st := &Status{
		IsXFS:        true,
		FilesystemID: uint64(stat.Dev),
		Mode:         fi.Mode(),
		UID:          stat.Uid,
		GID:          stat.Gid,
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Read-only handle opened solely to give quotactl_fd below an fd; this
	// whole function only reads, so a failing Close here cannot lose data.
	defer func() { _ = f.Close() }()

	st.AccountingEnabled, st.EnforcementEnabled, err = projectQuotaState(int(f.Fd()))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return st, nil
}

// projectQuotaState reports whether project quota accounting and enforcement
// are on for the filesystem fd is on.
func projectQuotaState(fd int) (accounting, enforcement bool, err error) {
	var qs fsQuotaStat
	switch err := quotactlFd(fd, qcmd(qXGetQStat, prjQuota), 0, unsafe.Pointer(&qs)); {
	case err == nil:
		return qs.Flags&xfsQuotaPDQAcct != 0, qs.Flags&xfsQuotaPDQEnfd != 0, nil
	case errors.Is(err, unix.ENOSYS):
		// XFS returns ENOSYS from Q_XGETQSTAT, not zeroed flags, when
		// project quota was never turned on for this mount at all — i.e.
		// mounted with neither prjquota nor pqnoenforce, ever (`mount`
		// reports this as "noquota").
		return false, false, nil
	default:
		return false, false, fmt.Errorf("quotactl_fd(Q_XGETQSTAT): %w", err)
	}
}

// CheckUsable returns nil only when the filesystem can both account and
// enforce. The two failures are reported separately because their remedies
// differ enormously: accounting is mount-time only, enforcement is live.
func CheckUsable(path string) error {
	st, err := Probe(path)
	if err != nil {
		return err
	}
	if !st.AccountingEnabled {
		return newUnsupported(path, ReasonQuotaAccountingDisabled,
			"remount with -o prjquota (requires draining the node)",
			ErrQuotaAccountingDisabled)
	}
	if !st.EnforcementEnabled {
		return newUnsupported(path, ReasonQuotaEnforcementDisabled,
			fmt.Sprintf("xfs_quota -x -c 'enable -p' %s (no remount needed)", path),
			ErrQuotaEnforcementDisabled)
	}
	// Last, deliberately. The quota faults above have remedies an
	// operator can act on immediately; this one is a permissions
	// mistake, and reporting it ahead of "this is not even XFS" would
	// bury the larger problem.
	if err := CheckPoolRootMode(path, st.Mode, st.UID, st.GID); err != nil {
		return err
	}
	return nil
}
