// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"errors"
	"io/fs"
	"syscall"
)

// Teardown removes a volume from the filesystem in the order the design
// requires: mark the descriptor Releasing, remove the volume directory,
// then remove the descriptor.
//
// It never waits for free space, not even for the mark: on a full pool the
// removal is what makes room.
func Teardown(poolRoot, volumeID, volumePath string) error {
	if err := MarkReleasing(poolRoot, volumeID); err != nil &&
		!errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	if err := RemoveVolumeDir(volumePath); err != nil {
		return err
	}
	return RemoveDescriptor(poolRoot, volumeID)
}
