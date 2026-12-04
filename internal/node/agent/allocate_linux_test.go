// SPDX-License-Identifier: Apache-2.0

//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// The kernel's own answers for the states an ID before the first free one can
// be in, and for the one that is free.
func TestRealXFSAllocationSkipsIDsThatLeftoverDirectoriesCarry(t *testing.T) {
	mnt := newLoopbackFS(t)
	fs := realVolumeFilesystem{}

	// 1000 holds data and 1001 is an empty directory. 1002 has limits and no
	// files.
	mustMkTree(t, filepath.Join(mnt, "leftover-data"), 0)
	mustMkTree(t, filepath.Join(mnt, "leftover-empty"), 0)
	for dir, id := range map[string]uint32{"leftover-data": 1000, "leftover-empty": 1001} {
		if err := fs.Stamp(filepath.Join(mnt, dir), id); err != nil {
			t.Fatalf("stamping %s: %v", dir, err)
		}
	}
	mustMkTree(t, filepath.Join(mnt, "leftover-data"), 3)
	if err := fs.ApplyLimits(mnt, 1002, 1<<20, 100); err != nil {
		t.Fatalf("ApplyLimits: %v", err)
	}

	r, _, pool := allocationFixture(t, v1alpha1.ProjectIDRange{Start: 1000, End: 1099})
	r.FS = fs
	pool.Spec.Path = mnt
	ctx := context.Background()

	target := allocationTarget(pool)
	id, err := r.nextProjectID(ctx, target, pool)
	if err != nil || id != 1002 {
		t.Fatalf("nextProjectID = %d, %v, want 1002", id, err)
	}

	// 1003 has no quota record at all.
	if err := os.Mkdir(filepath.Join(mnt, "taker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fs.Stamp(filepath.Join(mnt, "taker"), 1002); err != nil {
		t.Fatalf("stamping the taker: %v", err)
	}
	id, err = r.nextProjectID(ctx, target, pool)
	if err != nil || id != 1003 {
		t.Fatalf("nextProjectID = %d, %v, want 1003", id, err)
	}

	// Adopting one of the leftovers keeps the ID its tree already carries.
	target.Spec.Path = filepath.Join(mnt, "leftover-data")
	id, err = r.nextProjectID(ctx, target, pool)
	if err != nil || id != 1000 {
		t.Fatalf("nextProjectID for the leftover itself = %d, %v, want 1000", id, err)
	}
}
