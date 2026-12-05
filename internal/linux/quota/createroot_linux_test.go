// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func TestCreatePoolRootUnderAQuotaMount(t *testing.T) {
	mnt := testutil.NewFS(t, testutil.Options{})
	root := filepath.Join(mnt, "default")

	// A umask that would leave the directory 0000 if the mode were left to
	// mkdir.
	old := syscall.Umask(0o777)
	err := quota.CreatePoolRoot(root)
	syscall.Umask(old)
	if err != nil {
		t.Fatalf("CreatePoolRoot: %v", err)
	}
	if err := quota.CheckUsable(root); err != nil {
		t.Fatalf("CheckUsable on the created root: %v", err)
	}
}

// An existing path is the caller's to inspect; CreatePoolRoot must not fix
// its mode.
func TestCreatePoolRootLeavesAnExistingPathAlone(t *testing.T) {
	mnt := testutil.NewFS(t, testutil.Options{})
	root := filepath.Join(mnt, "default")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := quota.CreatePoolRoot(root); err != nil {
		t.Fatalf("CreatePoolRoot on an existing path: %v", err)
	}
	fi, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %04o, want the existing 0755 untouched", fi.Mode().Perm())
	}
}

func TestCreatePoolRootRefuses(t *testing.T) {
	testutil.RequireRoot(t)

	cases := []struct {
		name string
		// root returns the pool root to create.
		root func(t *testing.T) string
	}{
		{"parent is a directory inside the mount, not its root", func(t *testing.T) string {
			mnt := testutil.NewFS(t, testutil.Options{})
			if err := os.Mkdir(filepath.Join(mnt, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(mnt, "sub", "default")
		}},
		{"parent is an unmounted directory", func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "default")
		}},
		{"parent does not exist", func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "absent", "default")
		}},
		{"enforcement is off", func(t *testing.T) string {
			return filepath.Join(testutil.NewFS(t, testutil.Options{NoEnforce: true}), "default")
		}},
		{"accounting is off", func(t *testing.T) string {
			return filepath.Join(testutil.NewFS(t, testutil.Options{NoQuota: true}), "default")
		}},
		{"the mount is not XFS", func(t *testing.T) string {
			return filepath.Join(testutil.NewFS(t, testutil.Options{NotXFS: true}), "default")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := c.root(t)
			err := quota.CreatePoolRoot(root)
			if !errors.Is(err, quota.ErrPathMissing) {
				t.Fatalf("CreatePoolRoot(%s) = %v, want a refusal wrapping ErrPathMissing", root, err)
			}
			if quota.ReasonFor(err) != quota.ReasonPoolPathMissing {
				t.Errorf("reason = %q, want %q", quota.ReasonFor(err), quota.ReasonPoolPathMissing)
			}
			if _, statErr := os.Lstat(root); !os.IsNotExist(statErr) {
				t.Errorf("%s exists after a refusal (lstat: %v)", root, statErr)
			}
		})
	}
}
