// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/uubk/local-volume-csi/internal/node/agent"
)

func TestControllerGetCapabilities(t *testing.T) {
	c := &Controller{}

	resp, err := c.ControllerGetCapabilities(
		context.Background(), &csispec.ControllerGetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}

	got := map[csispec.ControllerServiceCapability_RPC_Type]bool{}
	for _, capability := range resp.GetCapabilities() {
		rpc := capability.GetRpc()
		if rpc == nil {
			t.Fatalf("capability %v carries no Rpc", capability)
		}
		got[rpc.GetType()] = true
	}

	want := []csispec.ControllerServiceCapability_RPC_Type{
		csispec.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csispec.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csispec.ControllerServiceCapability_RPC_GET_CAPACITY,
	}
	for _, w := range want {
		if !got[w] {
			t.Fatalf("capability %v is missing; advertised set is %v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("advertised %d capabilities, want exactly %d: %v", len(got), len(want), got)
	}

	// Named individually rather than left to the length check, because each absence is a
	// design decision someone will be tempted to undo.
	for _, refused := range []csispec.ControllerServiceCapability_RPC_Type{
		csispec.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csispec.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csispec.ControllerServiceCapability_RPC_CLONE_VOLUME,
		csispec.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csispec.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
	} {
		if got[refused] {
			t.Fatalf("capability %v is advertised and must not be", refused)
		}
	}
}

// An unset poll interval must fall back to the default, not busy-loop.
func TestControllerAccessorsFallBackToDefaults(t *testing.T) {
	c := &Controller{}

	if got := c.defaultVolumeSize(); got != DefaultVolumeSize {
		t.Fatalf("defaultVolumeSize = %d, want %d", got, DefaultVolumeSize)
	}
	if got := c.provisionTimeout(); got != DefaultProvisionTimeout {
		t.Fatalf("provisionTimeout = %v, want %v", got, DefaultProvisionTimeout)
	}
	if got := c.pollInterval(); got != DefaultPollInterval {
		t.Fatalf("pollInterval = %v, want %v", got, DefaultPollInterval)
	}
	if got := c.nodeStatusMaxAge(); got != DefaultNodeStatusMaxAge {
		t.Fatalf("nodeStatusMaxAge = %v, want %v", got, DefaultNodeStatusMaxAge)
	}
	if c.now().IsZero() {
		t.Fatal("now() returned the zero time; staleness would treat every status as ancient")
	}
}

// Explicit values must win, or the flags in cmd/controller are inert.
// Each value differs from its default so the difference is observable.
func TestControllerAccessorsPreferExplicitValues(t *testing.T) {
	fixed := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	c := &Controller{
		DefaultVolumeSize: 7,
		ProvisionTimeout:  11 * time.Second,
		PollInterval:      13 * time.Millisecond,
		NodeStatusMaxAge:  17 * time.Second,
		Now:               func() time.Time { return fixed },
	}

	if got := c.defaultVolumeSize(); got != 7 {
		t.Fatalf("defaultVolumeSize = %d, want 7", got)
	}
	if got := c.provisionTimeout(); got != 11*time.Second {
		t.Fatalf("provisionTimeout = %v, want 11s", got)
	}
	if got := c.pollInterval(); got != 13*time.Millisecond {
		t.Fatalf("pollInterval = %v, want 13ms", got)
	}
	if got := c.nodeStatusMaxAge(); got != 17*time.Second {
		t.Fatalf("nodeStatusMaxAge = %v, want 17s", got)
	}
	if got := c.now(); !got.Equal(fixed) {
		t.Fatalf("now = %v, want %v", got, fixed)
	}
}

// The controller binary must not link the node agent's
// filesystem and quota seams, so it restates the agent's resync period
// as its own constant. This test imports internal/node/agent -- a TEST import,
// which costs the binary nothing -- so the two cannot drift.
func TestNodeStatusMaxAgeTracksTheAgentResyncPeriod(t *testing.T) {
	if want := 3 * agent.DefaultResyncPeriod; DefaultNodeStatusMaxAge != want {
		t.Fatalf("DefaultNodeStatusMaxAge = %v, want 3x agent.DefaultResyncPeriod (%v); "+
			"the agent's publication interval changed and this constant did not",
			DefaultNodeStatusMaxAge, want)
	}
}
