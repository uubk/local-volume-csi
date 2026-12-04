// SPDX-License-Identifier: Apache-2.0

package volumefs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The mode must be exactly 0777. os.Mkdir applies the process umask —
// typically 022, giving 0755 — so a create-only implementation silently
// produces the wrong mode, and a test that asserted "whatever Mkdir gave"
// would pass while being wrong.
func TestCreateVolumeDirAppliesExactMode(t *testing.T) {
	// Force a umask that would corrupt the mode if it were not chmodded.
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)

	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")

	if err := CreateVolumeDir(path); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("not a directory")
	}
	if perm := info.Mode().Perm(); perm != VolumeDirMode {
		t.Errorf("mode = %#o, want %#o — umask was not compensated for", perm, VolumeDirMode)
	}
}

// Provisioning must be resumable after a crash, so creating a directory
// that already exists succeeds and re-asserts the mode.
func TestCreateVolumeDirIsIdempotentAndRepairsMode(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")

	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("pre-create: %v", err)
	}
	if err := CreateVolumeDir(path); err != nil {
		t.Fatalf("CreateVolumeDir on an existing directory: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != VolumeDirMode {
		t.Errorf("mode = %#o, want %#o — an existing directory was left with the wrong mode", perm, VolumeDirMode)
	}
}

// A path that exists but is a file is a configuration error, not something
// to silently replace.
func TestCreateVolumeDirRejectsAFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")
	if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("pre-create: %v", err)
	}

	if err := CreateVolumeDir(path); err == nil {
		t.Error("CreateVolumeDir replaced a regular file, want an error")
	}
}

func TestRemoveVolumeDirRemovesContents(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")
	if err := CreateVolumeDir(path); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "data"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := RemoveVolumeDir(path); err != nil {
		t.Fatalf("RemoveVolumeDir: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("directory still present: %v", err)
	}
}

// Teardown is resumable, so removing an absent directory succeeds.
func TestRemoveVolumeDirIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := RemoveVolumeDir(filepath.Join(root, "never-created")); err != nil {
		t.Errorf("RemoveVolumeDir on a missing directory returned %v, want nil", err)
	}
}

func TestVolumeDirExists(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")

	exists, err := VolumeDirExists(path)
	if err != nil {
		t.Fatalf("VolumeDirExists: %v", err)
	}
	if exists {
		t.Error("reported present before creation")
	}

	if err := CreateVolumeDir(path); err != nil {
		t.Fatalf("CreateVolumeDir: %v", err)
	}
	exists, err = VolumeDirExists(path)
	if err != nil {
		t.Fatalf("VolumeDirExists: %v", err)
	}
	if !exists {
		t.Error("reported absent after creation")
	}
}

// A file where a volume directory should be is not "exists" — spec
// A missing directory becomes VolumeDataMissing, and a file
// must not be mistaken for the data being present.
func TestVolumeDirExistsRejectsAFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pvc-3f2c1b9e")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := VolumeDirExists(path); err == nil {
		t.Error("VolumeDirExists accepted a regular file, want an error")
	}
}
