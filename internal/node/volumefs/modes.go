// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"fmt"
	"os"
)

// PublishedDirMode is the mode a volume directory receives when the
// consuming pod declares an fsGroup: group-restricted, with setgid so
// every entry created inside inherits the group.
const PublishedDirMode os.FileMode = os.ModeSetgid | 0o770

// The two strings LocalVolume.status.appliedMode carries. Four octal digits,
// which is what an operator reads in kubectl
// output.
const (
	ModeWorldWritable = "0777"
	ModeGroupSetgid   = "2770"
)

// PublishMode reports the mode a publish must apply and the string form
// status.appliedMode carries.
func PublishMode(mountGroup int64, present bool) (os.FileMode, string) {
	if !present {
		return VolumeDirMode, ModeWorldWritable
	}
	return PublishedDirMode, ModeGroupSetgid
}

// ApplyPublishMode sets a volume directory's group and mode for one
// publish, returning the mode's string form.
func ApplyPublishMode(dir string, mountGroup int64, present bool) (string, error) {
	mode, label := PublishMode(mountGroup, present)

	if present {
		if err := os.Chown(dir, -1, int(mountGroup)); err != nil {
			return "", fmt.Errorf("setting mount group %d on %s: %w", mountGroup, dir, err)
		}
	}

	// chmod AFTER chown, never before. Mutation testing (chown and
	// chmod swapped, run against both this package's unit suite and the
	// privileged VM suite) found this is Linux portability insurance,
	// not a Linux correctness requirement: on Linux 6.8 aarch64 the
	// swap produced no observable failure, because chown on a directory
	// does not clear setgid there.
	if err := os.Chmod(dir, mode); err != nil {
		return "", fmt.Errorf("setting mode %s on %s: %w", label, dir, err)
	}
	return label, nil
}

// ReadVolumeMode reports the mode a volume directory actually carries,
// in the form status.appliedMode publishes.
func ReadVolumeMode(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", dir, err)
	}
	return FormatMode(info.Mode()), nil
}

// FormatMode renders permission bits plus the three special bits as four
// octal digits.
func FormatMode(mode os.FileMode) string {
	bits := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&os.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&os.ModeSticky != 0 {
		bits |= 0o1000
	}
	return fmt.Sprintf("%04o", bits)
}

// IsPublishedMode reports whether a publish has narrowed this directory.
func IsPublishedMode(mode os.FileMode) bool { return mode&os.ModeSetgid != 0 }
