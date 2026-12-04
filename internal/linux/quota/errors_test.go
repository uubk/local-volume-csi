// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestUnsupportedErrorCarriesRemedy(t *testing.T) {
	err := &UnsupportedError{
		Path:   "/opt/local-volume",
		Reason: "QuotaEnforcementDisabled",
		Remedy: "xfs_quota -x -c 'enable -p' /opt/local-volume",
		cause:  ErrQuotaEnforcementDisabled,
	}

	if !errors.Is(err, ErrQuotaEnforcementDisabled) {
		t.Error("errors.Is should match the wrapped cause")
	}
	if errors.Is(err, ErrQuotaAccountingDisabled) {
		t.Error("enforcement and accounting failures must not be conflated")
	}
	if !strings.Contains(err.Error(), "enable -p") {
		t.Errorf("remedy missing from message: %s", err.Error())
	}
}

func TestPoolRootModeGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    os.FileMode
		uid     uint32
		gid     uint32
		wantErr bool
		// catches names the wrong implementation this row would fail.
		catches string
	}{
		{
			name: "0700 root:root is the only acceptable state",
			mode: 0o700, uid: 0, gid: 0, wantErr: false,
			catches: "a gate that rejects everything",
		},
		{
			name: "0755 is refused", mode: 0o755, uid: 0, gid: 0, wantErr: true,
			catches: "no gate at all -- this is the mode the e2e VM shipped",
		},
		{
			name: "0701 is refused", mode: 0o701, uid: 0, gid: 0, wantErr: true,
			catches: "a gate checking only the group and owner bits; 0701 " +
				"grants world EXECUTE, which is exactly the traversal this forbids",
		},
		{
			name: "0770 is refused", mode: 0o770, uid: 0, gid: 0, wantErr: true,
			catches: "a gate checking only the world bits",
		},
		{
			name: "0700 owned by a non-root user is refused",
			mode: 0o700, uid: 1000, gid: 0, wantErr: true,
			catches: "a gate checking the mode but not the owner; a 0700 " +
				"directory owned by uid 1000 is fully open to uid 1000",
		},
		{
			name: "0700 with a non-root group is refused",
			mode: 0o700, uid: 0, gid: 1000, wantErr: true,
			catches: "a gate checking the owner but not the group",
		},
		{
			name: "a setgid pool root is refused",
			mode: 0o700 | os.ModeSetgid, uid: 0, gid: 0, wantErr: true,
			catches: "a gate comparing only mode.Perm(); os.FileMode(0o042700).Perm() " +
				"is still 0700, so a setgid pool root reads as clean, and volumefs " +
				"never re-chmods a pre-existing published directory to clear the bit " +
				"it inherited",
		},
		{
			name: "a setuid pool root is refused",
			mode: 0o700 | os.ModeSetuid, uid: 0, gid: 0, wantErr: true,
			catches: "a gate comparing only mode.Perm(); a setuid pool root also reads " +
				"as 0700 under .Perm() alone",
		},
		{
			name: "a sticky pool root is refused",
			mode: 0o700 | os.ModeSticky, uid: 0, gid: 0, wantErr: true,
			catches: "a gate comparing only mode.Perm(); a sticky pool root also reads " +
				"as 0700 under .Perm() alone",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckPoolRootMode("/pool", tc.mode, tc.uid, tc.gid)
			if tc.wantErr && err == nil {
				t.Fatalf("want an error (catches: %s), got nil", tc.catches)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("want nil (catches: %s), got %v", tc.catches, err)
			}
			if tc.wantErr && !errors.Is(err, ErrPoolPathInsecureMode) {
				t.Fatalf("error does not wrap ErrPoolPathInsecureMode: %v", err)
			}
		})
	}
}

func TestSentinelErrorsAreDistinct(t *testing.T) {
	all := []error{
		ErrNotXFS,
		ErrQuotaAccountingDisabled,
		ErrQuotaEnforcementDisabled,
		ErrPathMissing,
		ErrNotADirectory,
		ErrPoolPathInsecureMode,
	}
	for i, a := range all {
		for j, b := range all {
			if i != j && errors.Is(a, b) {
				t.Errorf("sentinel %d matches %d; they must be distinguishable", i, j)
			}
		}
	}
}
