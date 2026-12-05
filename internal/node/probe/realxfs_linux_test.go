// SPDX-License-Identifier: Apache-2.0

//go:build linux

package probe

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
	"github.com/uubk/local-volume-csi/internal/preflight"
)

// findFS returns the report entry for mnt.
func findFS(t *testing.T, r *preflight.NodeReport, mnt string) preflight.Filesystem {
	t.Helper()
	for _, f := range r.Filesystems {
		if f.MountPoint == mnt {
			return f
		}
	}
	t.Fatalf("%s not among the reported filesystems: %+v", mnt, r.Filesystems)
	return preflight.Filesystem{}
}

func TestRealXFSCollect(t *testing.T) {
	usable := testutil.NewFS(t, testutil.Options{})
	noEnforce := testutil.NewFS(t, testutil.Options{NoEnforce: true})
	noQuota := testutil.NewFS(t, testutil.Options{NoQuota: true})

	pool := filepath.Join(usable, "default")
	if err := os.Mkdir(pool, 0o700); err != nil {
		t.Fatal(err)
	}
	loose := filepath.Join(usable, "loose")
	if err := os.Mkdir(loose, 0o755); err != nil {
		t.Fatal(err)
	}

	r, err := Collect(Options{
		HostRoot:  "/",
		MountInfo: "/proc/self/mountinfo",
		PoolPaths: []string{pool, loose, filepath.Join(noEnforce, "missing")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Kernel.Supported {
		t.Fatalf("kernel %s reported unsupported", r.Kernel.Release)
	}

	if f := findFS(t, r, usable); f.Verdict != preflight.VerdictUsable ||
		f.Suggestion == nil || f.Suggestion.State != preflight.SuggestionReady {
		t.Errorf("usable = %+v %+v", f, f.Suggestion)
	}
	if f := findFS(t, r, noEnforce); f.Verdict != quota.ReasonQuotaEnforcementDisabled ||
		f.Suggestion == nil || f.Suggestion.State != preflight.SuggestionMissing {
		t.Errorf("pqnoenforce = %+v %+v", f, f.Suggestion)
	}
	if f := findFS(t, r, noQuota); f.Verdict != quota.ReasonQuotaAccountingDisabled || f.Suggestion != nil {
		t.Errorf("noquota = %+v", f)
	}

	want := []string{preflight.VerdictUsable, quota.ReasonPoolPathInsecureMode, quota.ReasonPoolPathMissing}
	for i, v := range want {
		if r.PoolPaths[i].Verdict != v {
			t.Errorf("pool %s = %+v, want %s", r.PoolPaths[i].Path, r.PoolPaths[i], v)
		}
	}
}
