// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

func TestReasonForError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"not xfs", quota.ErrNotXFS, ReasonNotXFS},
		{"accounting off", quota.ErrQuotaAccountingDisabled, ReasonQuotaAccountingDisabled},
		{"enforcement off", quota.ErrQuotaEnforcementDisabled, ReasonQuotaEnforcementDisabled},
		{"path missing", quota.ErrPathMissing, ReasonPoolPathMissing},
		{"not a directory", quota.ErrNotADirectory, ReasonPoolPathNotADirectory},
		{"insecure pool root mode", quota.ErrPoolPathInsecureMode, ReasonPoolPathInsecureMode},
		{"unrecognised", errors.New("something else"), ReasonInternalError},
		{
			// CheckUsable wraps its sentinels, so unwrapping must work
			// through at least one layer or every real error from the
			// filesystem lands on InternalError.
			name: "wrapped sentinel unwraps",
			err:  fmt.Errorf("probing /opt/local-volume: %w", quota.ErrQuotaEnforcementDisabled),
			want: ReasonQuotaEnforcementDisabled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReasonForError(tc.err); got != tc.want {
				t.Errorf("ReasonForError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// Accounting and enforcement must never collapse onto one reason. Their
// remedies differ enormously — accounting needs a remount and in practice
// a drain, enforcement is a live one-liner.
func TestAccountingAndEnforcementReasonsAreDistinct(t *testing.T) {
	accounting := ReasonForError(quota.ErrQuotaAccountingDisabled)
	enforcement := ReasonForError(quota.ErrQuotaEnforcementDisabled)

	if accounting == enforcement {
		t.Fatalf("both faults map to %q; their remedies differ", accounting)
	}
}

// An IdentityError carries its own reason and must pass it through rather
// than being flattened to InternalError.
func TestReasonForErrorHonoursIdentityError(t *testing.T) {
	err := &IdentityError{Reason: ReasonDuplicateNodeIdentity, Message: "two nodes"}

	if got := ReasonForError(err); got != ReasonDuplicateNodeIdentity {
		t.Errorf("ReasonForError(IdentityError) = %q, want %q", got, ReasonDuplicateNodeIdentity)
	}
}

// This package must not keep its own copy of the six reasons quota already
// stamps on UnsupportedError. If someone re-literalises either side, this
// fails.
func TestSharedReasonsAreQuotasOwn(t *testing.T) {
	shared := map[string][2]string{
		"NotXFS":                   {ReasonNotXFS, quota.ReasonNotXFS},
		"QuotaAccountingDisabled":  {ReasonQuotaAccountingDisabled, quota.ReasonQuotaAccountingDisabled},
		"QuotaEnforcementDisabled": {ReasonQuotaEnforcementDisabled, quota.ReasonQuotaEnforcementDisabled},
		"PoolPathMissing":          {ReasonPoolPathMissing, quota.ReasonPoolPathMissing},
		"PoolPathNotADirectory":    {ReasonPoolPathNotADirectory, quota.ReasonPoolPathNotADirectory},
		"PoolPathInsecureMode":     {ReasonPoolPathInsecureMode, quota.ReasonPoolPathInsecureMode},
	}
	for name, pair := range shared {
		if pair[0] != pair[1] {
			t.Errorf("%s: agent has %q, quota has %q", name, pair[0], pair[1])
		}
		if pair[0] != name {
			t.Errorf("%s: value is %q, want the name itself — these are operator-facing", name, pair[0])
		}
	}
}
