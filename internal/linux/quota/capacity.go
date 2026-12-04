// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Capacity reports a filesystem's block and inode capacity.
type Capacity struct {
	TotalBytes uint64
	AvailBytes uint64

	// TotalInodes and FreeInodes are statfs f_files and f_ffree. XFS counts in both
	// only the inodes that still fit into free space, so TotalInodes falls once less
	// than imaxpct of the filesystem is free.
	TotalInodes uint64
	FreeInodes  uint64

	// MaxInodes is how many inodes the filesystem can hold when nothing else takes
	// the space. It depends on its geometry alone, and equals TotalInodes while the
	// filesystem is empty.
	MaxInodes uint64

	// BlockBytes is statfs f_bsize, the filesystem's block size.
	BlockBytes uint64
}

// GetCapacity reads capacity for the filesystem containing path.
func GetCapacity(path string) (*Capacity, error) {
	var sfs unix.Statfs_t
	if err := unix.Statfs(path, &sfs); err != nil {
		return nil, fmt.Errorf("statfs %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// Read-only handle for the ioctl below; a failing Close cannot lose data.
	defer func() { _ = f.Close() }()
	geom, err := getGeometry(int(f.Fd()))
	if err != nil {
		return nil, fmt.Errorf("XFS_IOC_FSGEOMETRY on %s: %w", path, err)
	}

	bs := uint64(sfs.Bsize)
	return &Capacity{
		TotalBytes: sfs.Blocks * bs,
		// Bavail, not Bfree: root-reserved blocks are not available to us.
		AvailBytes:  sfs.Bavail * bs,
		TotalInodes: sfs.Files,
		FreeInodes:  sfs.Ffree,
		MaxInodes:   geom.maxInodes(),
		BlockBytes:  bs,
	}, nil
}
