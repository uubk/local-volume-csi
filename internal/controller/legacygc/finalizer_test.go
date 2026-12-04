// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// TestFinalizerMatchesTheAgent pins the restated finalizer constant
// against the agent's.
func TestFinalizerMatchesTheAgent(t *testing.T) {
	if finalizerNodeCleanup != agent.FinalizerNodeCleanup {
		t.Fatalf("finalizerNodeCleanup = %q, agent.FinalizerNodeCleanup = %q; a cleanup "+
			"record carrying a finalizer the agent does not clear is an object nothing can "+
			"ever delete", finalizerNodeCleanup, agent.FinalizerNodeCleanup)
	}
}
