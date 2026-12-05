// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"fmt"
	"os"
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

// CheckQuota returns nil only when st shows project quota accounting and
// enforcement both active. path is the one the remedy names, which may differ
// from the path st was probed at when the caller reaches the host through a
// mounted root.
func CheckQuota(path string, st *Status) error {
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
	return nil
}
