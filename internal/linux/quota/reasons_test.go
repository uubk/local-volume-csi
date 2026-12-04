// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"testing"
)

// Every sentinel currently in the list below must classify, and no two may
// map to the same reason. This list is hand-maintained, not derived from
// the sentinels' own definitions, so it does NOT catch a sentinel added
// later and never added here — that one would silently surface as
// InternalError to an operator with no test failure to flag it.
func TestReasonForCoversEverySentinel(t *testing.T) {
	sentinels := []error{
		ErrNotXFS,
		ErrQuotaAccountingDisabled,
		ErrQuotaEnforcementDisabled,
		ErrPathMissing,
		ErrNotADirectory,
		ErrPoolPathInsecureMode,
	}

	seen := map[string]bool{}
	for _, sentinel := range sentinels {
		reason := ReasonFor(sentinel)
		if reason == "" {
			t.Errorf("ReasonFor(%v) = \"\", every sentinel must classify", sentinel)
			continue
		}
		if seen[reason] {
			t.Errorf("reason %q is used twice; accounting and enforcement in particular "+
				"must never collapse, their remedies differ", reason)
		}
		seen[reason] = true
	}
}

func TestReasonForUnknownErrorIsEmpty(t *testing.T) {
	if got := ReasonFor(errors.New("something else entirely")); got != "" {
		t.Errorf("ReasonFor(unclassified) = %q, want empty", got)
	}
}

func TestReasonForMapsInsecurePoolMode(t *testing.T) {
	if got := ReasonFor(ErrPoolPathInsecureMode); got != ReasonPoolPathInsecureMode {
		t.Fatalf("ReasonFor(ErrPoolPathInsecureMode) = %q, want %q",
			got, ReasonPoolPathInsecureMode)
	}
}
