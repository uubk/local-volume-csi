// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func TestGetCapacityReportsBlocksAndInodes(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	before, err := quota.GetCapacity(mnt)
	if err != nil {
		t.Fatalf("GetCapacity: %v", err)
	}

	// TotalBytes must land in the right ballpark for the 512 MB image this
	// fixture created, not merely be nonzero. XFS metadata overhead brings
	// usable capacity somewhat below 512 MB, but a generous band still
	// catches a stub, a units error (KiB vs bytes), or a Bsize mix-up
	// (which would be off by a power of 2, e.g. a factor of 8 or 1024).
	const (
		lowerBound = 256 << 20
		upperBound = 512 << 20
	)
	if before.TotalBytes < lowerBound || before.TotalBytes > upperBound {
		t.Errorf("TotalBytes = %d, want between %d and %d for a 512 MB image",
			before.TotalBytes, lowerBound, upperBound)
	}
	if before.AvailBytes > before.TotalBytes {
		t.Errorf("AvailBytes %d exceeds TotalBytes %d", before.AvailBytes, before.TotalBytes)
	}
	if before.TotalInodes == 0 {
		t.Fatalf("TotalInodes = 0, want inode capacity populated")
	}
	if before.FreeInodes > before.TotalInodes {
		t.Errorf("FreeInodes %d exceeds TotalInodes %d", before.FreeInodes, before.TotalInodes)
	}
	// The filesystem is freshly made and essentially empty, so free inodes
	// should sit close to total inodes -- not merely nonzero, which a
	// {1, 1, 1, 1} stub would also satisfy.
	if before.FreeInodes < before.TotalInodes*9/10 {
		t.Errorf("FreeInodes = %d of TotalInodes = %d on an empty filesystem, want free close to total",
			before.FreeInodes, before.TotalInodes)
	}

	// Write a known quantity of data and read capacity again. This is the
	// test that proves GetCapacity reads live kernel state (via statfs)
	// rather than returning a constant: AvailBytes must respond, while
	// TotalBytes -- a property of the filesystem, not its occupancy --
	// must not.
	const writeSize = 64 << 20 // 64 MiB
	if err := os.WriteFile(filepath.Join(mnt, "probe.bin"), make([]byte, writeSize), 0o600); err != nil {
		t.Fatalf("write probe file: %v", err)
	}
	syncFS(t, mnt)

	after, err := quota.GetCapacity(mnt)
	if err != nil {
		t.Fatalf("GetCapacity after write: %v", err)
	}

	if after.TotalBytes != before.TotalBytes {
		t.Errorf("TotalBytes changed after a write: before %d, after %d", before.TotalBytes, after.TotalBytes)
	}

	// Generous slack: this checks direction and rough magnitude, not
	// precision. Metadata overhead and allocation-group rounding both push
	// the true drop somewhat above the raw payload size.
	delta := int64(before.AvailBytes) - int64(after.AvailBytes)
	t.Logf("before: %+v", before)
	t.Logf("after:  %+v", after)
	t.Logf("AvailBytes delta: %d (write was %d bytes)", delta, writeSize)
	const minDelta = writeSize / 2
	const maxDelta = writeSize * 2
	if delta <= 0 {
		t.Errorf("AvailBytes did not decrease after a %d-byte write: before %d, after %d",
			writeSize, before.AvailBytes, after.AvailBytes)
	} else if delta < minDelta || delta > maxDelta {
		t.Errorf("AvailBytes dropped by %d for a %d-byte write, want between %d and %d",
			delta, writeSize, minDelta, maxDelta)
	}
}
