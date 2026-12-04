// SPDX-License-Identifier: Apache-2.0

//go:build linux

package testutil_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func TestNewFSCreatesUsableXFS(t *testing.T) {
	testutil.RequireRoot(t)

	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	// The mount point exists and is writable.
	probe := filepath.Join(mnt, "probe.txt")
	if err := os.WriteFile(probe, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write to %s: %v", probe, err)
	}

	got, err := os.ReadFile(probe)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
}

func TestNewFSCleansUpAfterTest(t *testing.T) {
	testutil.RequireRoot(t)

	var mnt string
	t.Run("inner", func(t *testing.T) {
		mnt = testutil.NewFS(t, testutil.Options{SizeMB: 512})
	})

	// After the subtest finishes, the mount must be gone.
	if mounted, err := testutil.IsMountPoint(mnt); err != nil {
		t.Fatalf("IsMountPoint: %v", err)
	} else if mounted {
		t.Fatalf("%s still mounted after cleanup", mnt)
	}
}

// A test that shuts its filesystem down leaves cleanup a mount that answers
// EIO.
func TestNewFSCleansUpAShutDownFilesystem(t *testing.T) {
	testutil.RequireRoot(t)

	var mnt string
	t.Run("inner", func(t *testing.T) {
		mnt = testutil.NewFS(t, testutil.Options{})
		testutil.Shutdown(t, mnt)
	})

	// The mount point went with its temporary directory, which a live mount
	// would have kept.
	if _, err := os.Lstat(mnt); !os.IsNotExist(err) {
		t.Fatalf("lstat %s = %v, want it unmounted and removed", mnt, err)
	}
}
