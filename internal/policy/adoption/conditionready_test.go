// SPDX-License-Identifier: Apache-2.0

package adoption

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// TestConditionReadyMatchesTheAgent pins conditionReady (evaluate.go)
// against internal/node/agent.ConditionReady.
func TestConditionReadyMatchesTheAgent(t *testing.T) {
	if conditionReady != agent.ConditionReady {
		t.Fatalf("conditionReady = %q, agent.ConditionReady = %q; adoption and the "+
			"agent that disagree here can no longer find each other's Ready condition at all",
			conditionReady, agent.ConditionReady)
	}
}
