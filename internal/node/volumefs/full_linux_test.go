// SPDX-License-Identifier: Apache-2.0

//go:build linux

package volumefs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// Deleting volumes is how a full pool is recovered, so it cannot depend on the pool
// having room for one more file.
func TestTeardownOnAFullFilesystem(t *testing.T) {
	testutil.RequireRoot(t)
	pool := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	path := filepath.Join(pool, "pvc-full")
	if err := volumefs.CreateVolumeDir(path); err != nil {
		t.Fatal(err)
	}
	if err := volumefs.WriteDescriptor(pool, volumefs.Descriptor{VolumeID: "pvc-full", Path: path, Phase: "Ready"}); err != nil {
		t.Fatal(err)
	}
	testutil.Fill(t, path)

	if err := volumefs.MarkReleasing(pool, "pvc-full"); err != nil {
		t.Fatalf("MarkReleasing: %v", err)
	}
	if d, err := volumefs.ReadDescriptor(pool, "pvc-full"); err != nil || d.Phase != volumefs.PhaseReleasing || d.Path != path {
		t.Fatalf("descriptor = %+v, %v, want the same one marked Releasing", d, err)
	}
	if err := volumefs.Teardown(pool, "pvc-full", path); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the volume directory is still there: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pool, "room-again"), []byte("x"), 0o600); err != nil {
		t.Fatalf("no space was freed: %v", err)
	}
}
