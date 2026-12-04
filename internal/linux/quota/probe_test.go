// SPDX-License-Identifier: Apache-2.0

//go:build linux

package quota_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
)

func TestProbeAcceptsXFSWithProjectQuota(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})

	st, err := quota.Probe(mnt)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if !st.IsXFS || !st.AccountingEnabled || !st.EnforcementEnabled {
		t.Fatalf("got %+v, want all true", st)
	}
	if st.FilesystemID == 0 {
		t.Error("FilesystemID must be populated for pool deduplication")
	}
}

func TestProbeRejectsNonXFS(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, NotXFS: true})

	_, err := quota.Probe(mnt)
	if !errors.Is(err, quota.ErrNotXFS) {
		t.Fatalf("got %v, want ErrNotXFS", err)
	}

	// The reason on the error must be the exported constant, not a
	// literal that happens to match today.
	var unsupported *quota.UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error %v is not an *UnsupportedError", err)
	}
	if unsupported.Reason != quota.ReasonNotXFS {
		t.Errorf("reason = %q, want %q", unsupported.Reason, quota.ReasonNotXFS)
	}
}

// pqnoenforce gives accounting without enforcement. The remedy for this is a
// live toggle, not a remount — so it must be distinguishable.
func TestProbeDistinguishesEnforcementFromAccounting(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, NoEnforce: true})

	st, err := quota.Probe(mnt)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if !st.AccountingEnabled {
		t.Error("accounting should be enabled under pqnoenforce")
	}
	if st.EnforcementEnabled {
		t.Error("enforcement should be disabled under pqnoenforce")
	}
}

func TestProbeRejectsMissingPath(t *testing.T) {
	_, err := quota.Probe(filepath.Join(t.TempDir(), "nope"))
	if !errors.Is(err, quota.ErrPathMissing) {
		t.Fatalf("got %v, want ErrPathMissing", err)
	}
}

// A subdirectory is a valid pool path: the shared-filesystem case means the
// pool is routinely not a mount point.
func TestProbeAcceptsSubdirectoryOfMount(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512})
	sub := filepath.Join(mnt, "pool")
	if err := mkdir(sub); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	st, err := quota.Probe(sub)
	if err != nil {
		t.Fatalf("Probe on subdirectory: %v", err)
	}
	if !st.IsXFS {
		t.Error("subdirectory of an XFS mount is still XFS")
	}
}

func TestCheckUsableRejectsNoEnforceWithLiveRemedy(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, NoEnforce: true})

	err := quota.CheckUsable(mnt)
	if !errors.Is(err, quota.ErrQuotaEnforcementDisabled) {
		t.Fatalf("got %v, want ErrQuotaEnforcementDisabled", err)
	}
	if !strings.Contains(err.Error(), "no remount needed") {
		t.Errorf("remedy should say a remount is unnecessary: %s", err)
	}

	// The reason on the error must be the exported constant, not a
	// literal that happens to match today.
	var unsupported *quota.UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error %v is not an *UnsupportedError", err)
	}
	if unsupported.Reason != quota.ReasonQuotaEnforcementDisabled {
		t.Errorf("reason = %q, want %q", unsupported.Reason, quota.ReasonQuotaEnforcementDisabled)
	}
}

// TestCheckUsableRejectsNoQuotaWithRemountRemedy exercises the accounting
// half of CheckUsable's two rejection branches, which NoEnforce alone can
// never reach: pqnoenforce leaves accounting on and disables only
// enforcement, so a filesystem mounted with neither option is the only
// fixture that turns accounting itself off. The remedy must name a remount
// (accounting is mount-time only), not the live `enable -p` toggle that
// applies to enforcement.
func TestCheckUsableRejectsNoQuotaWithRemountRemedy(t *testing.T) {
	testutil.RequireRoot(t)
	mnt := testutil.NewFS(t, testutil.Options{SizeMB: 512, NoQuota: true})

	st, err := quota.Probe(mnt)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if st.AccountingEnabled {
		t.Error("accounting should be disabled without prjquota or pqnoenforce")
	}

	err = quota.CheckUsable(mnt)
	if !errors.Is(err, quota.ErrQuotaAccountingDisabled) {
		t.Fatalf("got %v, want ErrQuotaAccountingDisabled", err)
	}
	if !strings.Contains(err.Error(), "remount") {
		t.Errorf("remedy should name the remount remedy: %s", err)
	}
	if strings.Contains(err.Error(), "enable -p") {
		t.Errorf("remedy should NOT be the live enable -p toggle (that's for enforcement, not accounting): %s", err)
	}

	// The reason on the error must be the exported constant, not a
	// literal that happens to match today.
	var unsupported *quota.UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("error %v is not an *UnsupportedError", err)
	}
	if unsupported.Reason != quota.ReasonQuotaAccountingDisabled {
		t.Errorf("reason = %q, want %q", unsupported.Reason, quota.ReasonQuotaAccountingDisabled)
	}
}

func mkdir(p string) error { return os.MkdirAll(p, 0o755) }
