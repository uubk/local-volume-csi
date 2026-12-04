// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"os"
	"path/filepath"
	"testing"
)

// seedVolume creates a pool root holding one volume directory and its
// descriptor, and returns the pool root and the volume's path.
func seedVolume(t *testing.T, volumeID string) (poolRoot, volumePath string) {
	t.Helper()

	poolRoot = t.TempDir()
	volumePath = filepath.Join(poolRoot, volumeID)
	if err := CreateVolumeDir(volumePath); err != nil {
		t.Fatalf("seeding the volume directory: %v", err)
	}
	if err := WriteDescriptor(poolRoot, Descriptor{
		VolumeID:       volumeID,
		NodeID:         "worker-07",
		Pool:           "default",
		Path:           volumePath,
		RequestedBytes: 10 << 30,
		InodeLimit:     2621440,
		ProjectID:      74213,
		Provenance:     "Native",
		Phase:          "Ready",
		QuotaMode:      "Enforce",
	}); err != nil {
		t.Fatalf("seeding the descriptor: %v", err)
	}
	return poolRoot, volumePath
}

func TestTeardownRemovesDirectoryAndDescriptor(t *testing.T) {
	poolRoot, volumePath := seedVolume(t, "pvc-teardown-happy")

	if err := Teardown(poolRoot, "pvc-teardown-happy", volumePath); err != nil {
		t.Fatalf("Teardown: %v", err)
	}

	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("volume directory still present: stat err = %v", err)
	}
	if _, err := os.Stat(DescriptorPath(poolRoot, "pvc-teardown-happy")); !os.IsNotExist(err) {
		t.Fatalf("descriptor still present: stat err = %v", err)
	}
}

// The ordering test. Step 2 is made to fail by giving the volume a path
// whose parent is a regular file, so os.RemoveAll returns ENOTDIR.
func TestTeardownMarksReleasingBeforeRemovingTheDirectory(t *testing.T) {
	poolRoot := t.TempDir()
	const volumeID = "pvc-teardown-ordering"

	blocker := filepath.Join(poolRoot, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("seeding the blocker file: %v", err)
	}
	volumePath := filepath.Join(blocker, volumeID)

	if err := WriteDescriptor(poolRoot, Descriptor{
		VolumeID: volumeID,
		NodeID:   "worker-07",
		Pool:     "default",
		Path:     volumePath,
		Phase:    "Ready",
	}); err != nil {
		t.Fatalf("seeding the descriptor: %v", err)
	}

	if err := Teardown(poolRoot, volumeID, volumePath); err == nil {
		t.Fatal("Teardown returned nil; the directory removal was supposed to fail")
	}

	d, err := ReadDescriptor(poolRoot, volumeID)
	if err != nil {
		t.Fatalf("descriptor must survive a failed directory removal: %v", err)
	}
	if d.Phase != PhaseReleasing {
		t.Fatalf("descriptor phase = %q, want %q — the mark must happen before the removal",
			d.Phase, PhaseReleasing)
	}
}

// A "recreated clean, pool wiped" node has a descriptor for
// no volume it holds. Finalizer removal on that node must not fail
// forever, so a missing descriptor at step 1 is not an error.
func TestTeardownToleratesAMissingDescriptor(t *testing.T) {
	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-teardown-nodesc")
	if err := CreateVolumeDir(volumePath); err != nil {
		t.Fatalf("seeding the volume directory: %v", err)
	}

	if err := Teardown(poolRoot, "pvc-teardown-nodesc", volumePath); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("volume directory still present: stat err = %v", err)
	}
}

// The resume of the second row: a descriptor marked Releasing
// with no directory is an interrupted delete, safe to finish.
func TestTeardownToleratesAMissingDirectory(t *testing.T) {
	poolRoot, volumePath := seedVolume(t, "pvc-teardown-nodir")
	if err := os.RemoveAll(volumePath); err != nil {
		t.Fatalf("removing the directory ahead of teardown: %v", err)
	}

	if err := Teardown(poolRoot, "pvc-teardown-nodir", volumePath); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if _, err := os.Stat(DescriptorPath(poolRoot, "pvc-teardown-nodir")); !os.IsNotExist(err) {
		t.Fatalf("descriptor still present: stat err = %v", err)
	}
}

// A corrupt descriptor must not wedge deletion. syncDescriptor already
// treats an unreadable descriptor as "rewrite it" — the CR is the source
// of truth — but Teardown tolerates only ENOENT, so a
// parse failure made MarkReleasing return, Teardown propagate, and the
// node agent fault forever with no path to self-heal.
func TestTeardownRecoversFromACorruptDescriptor(t *testing.T) {
	poolRoot, volumePath := seedVolume(t, "pvc-teardown-corrupt")

	if err := os.WriteFile(DescriptorPath(poolRoot, "pvc-teardown-corrupt"),
		[]byte("{ this is not json"), 0o600); err != nil {
		t.Fatalf("corrupting the descriptor: %v", err)
	}

	if err := Teardown(poolRoot, "pvc-teardown-corrupt", volumePath); err != nil {
		t.Fatalf("Teardown: %v; a corrupt descriptor must not block deletion "+
			"forever, or removing the volume needs a hand-edited finalizer", err)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("volume directory still present: stat err = %v", err)
	}
	if _, err := os.Stat(DescriptorPath(poolRoot, "pvc-teardown-corrupt")); !os.IsNotExist(err) {
		t.Fatalf("descriptor still present: stat err = %v", err)
	}
}

// The evidence half of the same case, isolated so it is not hidden by
// step 3 removing the descriptor: after MarkReleasing, a corrupt
// descriptor must be a READABLE one saying Releasing. Step 2 is made to
// fail the same way TestTeardownMarksReleasingBeforeRemovingTheDirectory
// does — a parent that is a regular file, so os.RemoveAll returns ENOTDIR
// — because that injection works identically as root, and
// `make test-integration` runs this package under sudo.
func TestTeardownRewritesACorruptDescriptorAsReleasing(t *testing.T) {
	poolRoot := t.TempDir()
	const volumeID = "pvc-teardown-corrupt-evidence"

	blocker := filepath.Join(poolRoot, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("seeding the blocker file: %v", err)
	}
	volumePath := filepath.Join(blocker, volumeID)

	if err := WriteDescriptor(poolRoot, Descriptor{
		VolumeID: volumeID,
		NodeID:   "worker-07",
		Pool:     "default",
		Path:     volumePath,
		Phase:    "Ready",
	}); err != nil {
		t.Fatalf("seeding the descriptor: %v", err)
	}
	if err := os.WriteFile(DescriptorPath(poolRoot, volumeID),
		[]byte("\x00\x01 not json at all"), 0o600); err != nil {
		t.Fatalf("corrupting the descriptor: %v", err)
	}

	if err := Teardown(poolRoot, volumeID, volumePath); err == nil {
		t.Fatal("Teardown returned nil; the directory removal was supposed to fail")
	}

	d, err := ReadDescriptor(poolRoot, volumeID)
	if err != nil {
		t.Fatalf("the descriptor is still unreadable after MarkReleasing: %v; a "+
			"corrupt descriptor left in place discards the evidence needed "+
			"to tell an interrupted delete from destroyed data", err)
	}
	if d.Phase != PhaseReleasing {
		t.Fatalf("descriptor phase = %q, want %q", d.Phase, PhaseReleasing)
	}
	if d.VolumeID != volumeID {
		t.Fatalf("descriptor volumeID = %q, want %q; the rewrite must still name "+
			"the volume it stands for", d.VolumeID, volumeID)
	}
}
