// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Sentinel causes. Callers match on these; the driver maps them onto the
// Ready condition reasons.
var (
	ErrNotXFS                   = errors.New("filesystem is not XFS")
	ErrQuotaAccountingDisabled  = errors.New("XFS project quota accounting is disabled")
	ErrQuotaEnforcementDisabled = errors.New("XFS project quota enforcement is disabled")
	ErrPathMissing              = errors.New("path does not exist")
	ErrNotADirectory            = errors.New("path is not a directory")

	// ErrNoQuotaRecord reports a project the kernel keeps no quota record
	// for: it has neither files nor limits. XFS also drops back to this once
	// the last of both is gone, so it does not mean the ID was never used.
	ErrNoQuotaRecord = errors.New("no quota record for this project")

	// ErrPoolPathInsecureMode reports a pool root that is not 0700
	// root:root. That mode is not optional: it is the
	// entire containment argument for 0777 volume directories, because a
	// root nobody can traverse is what stops an unprivileged process
	// reaching one.
	ErrPoolPathInsecureMode = errors.New("pool path is not 0700 root:root")
)

// UnsupportedError reports a filesystem that cannot back volumes, along with
// what an operator should actually do about it. The remedy is part of the
// error because the two quota failures need very different responses:
// accounting is mount-time only and needs a drain, while enforcement can be
// toggled live.
type UnsupportedError struct {
	Path   string
	Reason string
	Remedy string
	cause  error
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("%s: %s (%s); remedy: %s", e.Path, e.cause, e.Reason, e.Remedy)
}

func (e *UnsupportedError) Unwrap() error { return e.cause }

func newUnsupported(path, reason, remedy string, cause error) *UnsupportedError {
	return &UnsupportedError{Path: path, Reason: reason, Remedy: remedy, cause: cause}
}

// Ready condition reasons. These live here rather than only in the driver
// because UnsupportedError already carries them, and two independent lists
// of the same words drift silently.
const (
	ReasonNotXFS                   = "NotXFS"
	ReasonQuotaAccountingDisabled  = "QuotaAccountingDisabled"
	ReasonQuotaEnforcementDisabled = "QuotaEnforcementDisabled"
	ReasonPoolPathMissing          = "PoolPathMissing"
	ReasonPoolPathNotADirectory    = "PoolPathNotADirectory"
	ReasonPoolPathInsecureMode     = "PoolPathInsecureMode"
)

// forbiddenSpecialBits are the setuid, setgid and sticky bits, none of
// which the pool root may carry.
// Nothing in this driver ever sets any of the three, so their presence
// signals a filesystem shaped by something else -- and a setgid pool
// root is not merely irrelevant noise: os.FileMode(0o042700).Perm() is
// still 0700, so a permission-only comparison accepts it silently, and
// volumefs does not universally correct it.
const forbiddenSpecialBits = os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// CheckPoolRootMode reports whether a pool root's mode and ownership
// satisfy the requirement of exactly 0700 root:root and none of
// setuid, setgid or sticky.
func CheckPoolRootMode(path string, mode os.FileMode, uid, gid uint32) error {
	if mode.Perm() == 0o700 && mode&forbiddenSpecialBits == 0 && uid == 0 && gid == 0 {
		return nil
	}
	return newUnsupported(path, ReasonPoolPathInsecureMode,
		fmt.Sprintf("first confirm the filesystem you meant is actually mounted here -- "+
			"findmnt -T %s -- and only then: chmod 0700 %s && chown root:root %s. A plain "+
			"3-digit chmod like that already clears any setuid, setgid or sticky bit, so no "+
			"separate command is needed for those. The findmnt step is not ceremony: if the "+
			"pool is a mount point the chmod must be applied AFTER mounting, because what is "+
			"visible at the path is then the mounted filesystem's root inode rather than the "+
			"mountpoint directory -- and a MISSING mount is not visible from this error at "+
			"all. The legacy provisioner mounts the pool root's parent as hostPath "+
			"DirectoryOrCreate, so kubelet can recreate an unmounted pool root on the root "+
			"filesystem; where / is XFS with prjquota, every other check here passes and "+
			"chmod'ing would strand the pool on / with the real disk still unmounted",
			path, path, path),
		fmt.Errorf("%w: found %04o%s owned by %d:%d, want 0700 owned by 0:0 with no "+
			"setuid, setgid or sticky bit",
			ErrPoolPathInsecureMode, mode.Perm(), specialBitsSuffix(mode), uid, gid))
}

// specialBitsSuffix names any setuid/setgid/sticky bits mode carries, or
// "" when it carries none. Spelled out explicitly rather than left to
// FileMode's own %v formatting: the setgid marker this check exists to
// catch is exactly the kind of detail a generic mode dump could bury.
func specialBitsSuffix(mode os.FileMode) string {
	var bits []string
	if mode&os.ModeSetuid != 0 {
		bits = append(bits, "setuid")
	}
	if mode&os.ModeSetgid != 0 {
		bits = append(bits, "setgid")
	}
	if mode&os.ModeSticky != 0 {
		bits = append(bits, "sticky")
	}
	if len(bits) == 0 {
		return ""
	}
	return " +" + strings.Join(bits, "+")
}

// ReasonFor maps a sentinel onto its condition reason, or "" for an error
// this package does not classify.
func ReasonFor(cause error) string {
	switch {
	case errors.Is(cause, ErrNotXFS):
		return ReasonNotXFS
	case errors.Is(cause, ErrQuotaAccountingDisabled):
		return ReasonQuotaAccountingDisabled
	case errors.Is(cause, ErrQuotaEnforcementDisabled):
		return ReasonQuotaEnforcementDisabled
	case errors.Is(cause, ErrPathMissing):
		return ReasonPoolPathMissing
	case errors.Is(cause, ErrNotADirectory):
		return ReasonPoolPathNotADirectory
	case errors.Is(cause, ErrPoolPathInsecureMode):
		return ReasonPoolPathInsecureMode
	default:
		return ""
	}
}
