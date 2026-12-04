// SPDX-License-Identifier: Apache-2.0

package reaper

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// The three restated constants are pinned to internal/node/agent's here,
// through a TEST-ONLY import, because the controller binary must never
// link the agent's filesystem and quota seams. A
// drift in any of them is silent in production: the reaper would remove
// a finalizer nothing holds, or write a condition type nothing reads.
func TestRestatedConstantsMatchTheNodeAgents(t *testing.T) {
	if FinalizerNodeCleanup != agent.FinalizerNodeCleanup {
		t.Errorf("FinalizerNodeCleanup = %q, agent has %q", FinalizerNodeCleanup, agent.FinalizerNodeCleanup)
	}
	if ConditionReady != agent.ConditionReady {
		t.Errorf("ConditionReady = %q, agent has %q", ConditionReady, agent.ConditionReady)
	}
	if ReasonPending != agent.ReasonPending {
		t.Errorf("ReasonPending = %q, agent has %q", ReasonPending, agent.ReasonPending)
	}
}
