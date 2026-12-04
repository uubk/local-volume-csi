// SPDX-License-Identifier: Apache-2.0

package reaper

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/policy/reaper/reapertest"
)

// TestFixtureConstantsMatchTheEvaluator pins reapertest's restated
// ConditionReady, ReasonOrphaned and FinalizerNodeCleanup against this
// package's own, mirroring internal/policy/reaper/constants_test.go's pin of
// the same constants against the node agent's. reapertest cannot import this
// package (see its own comment on the restatement for the cycle), so this is
// the only direction the pin can run. A drift here is silent in production:
// the fixtures would stop describing a volume this package's own Evaluate
// actually marks or clears, and every test built on them would pass for the
// wrong reason.
func TestFixtureConstantsMatchTheEvaluator(t *testing.T) {
	if reapertest.ConditionReady != ConditionReady {
		t.Errorf("reapertest.ConditionReady = %q, reaper.ConditionReady = %q",
			reapertest.ConditionReady, ConditionReady)
	}
	if reapertest.ReasonOrphaned != ReasonOrphaned {
		t.Errorf("reapertest.ReasonOrphaned = %q, reaper.ReasonOrphaned = %q",
			reapertest.ReasonOrphaned, ReasonOrphaned)
	}
	if reapertest.FinalizerNodeCleanup != FinalizerNodeCleanup {
		t.Errorf("reapertest.FinalizerNodeCleanup = %q, reaper.FinalizerNodeCleanup = %q",
			reapertest.FinalizerNodeCleanup, FinalizerNodeCleanup)
	}
}
