// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/policy/swap/swaptest"
)

// TestFixtureConstantsMatchTheEvaluator pins swaptest's restated
// AnnotationSwap against this package's own, mirroring
// internal/policy/reaper/constants_test.go's pin of reapertest's restated
// constants. swaptest cannot import this package (see its own comment on the
// restatement for the cycle), so this is the only direction the pin can run.
// A drift here is silent in production: the fixtures would stop triggering
// the same swap this package's own Evaluate actually recognizes.
func TestFixtureConstantsMatchTheEvaluator(t *testing.T) {
	if swaptest.AnnotationSwap != AnnotationSwap {
		t.Errorf("swaptest.AnnotationSwap = %q, swap.AnnotationSwap = %q",
			swaptest.AnnotationSwap, AnnotationSwap)
	}
}
