// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"fmt"
	"os"
)

// VolumeDirMode is the mode a volume directory receives at provisioning.
const VolumeDirMode os.FileMode = 0o777

// CreateVolumeDir creates a volume's directory with exactly
// VolumeDirMode, and re-asserts that mode on an existing one.
func CreateVolumeDir(path string) error {
	info, err := os.Stat(path)
	switch {
	case err == nil && !info.IsDir():
		return fmt.Errorf("%s exists and is not a directory", path)
	case err == nil:
		if IsPublishedMode(info.Mode()) {
			return nil
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("stat %s: %w", path, err)
	default:
		if err := os.Mkdir(path, VolumeDirMode); err != nil {
			return fmt.Errorf("creating %s: %w", path, err)
		}
	}

	if err := os.Chmod(path, VolumeDirMode); err != nil {
		return fmt.Errorf("chmod %s: %w", path, err)
	}
	return nil
}

// RemoveVolumeDir removes a volume's directory and everything in it.
// Removing one that is already gone is not an error: teardown must be
// resumable after a crash between steps.
func RemoveVolumeDir(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("removing %s: %w", path, err)
	}
	return nil
}

// VolumeDirExists reports whether a volume's directory is present.
func VolumeDirExists(path string) (bool, error) {
	info, err := os.Stat(path)
	switch {
	case os.IsNotExist(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("stat %s: %w", path, err)
	case !info.IsDir():
		return false, fmt.Errorf("%s exists and is not a directory", path)
	default:
		return true, nil
	}
}
