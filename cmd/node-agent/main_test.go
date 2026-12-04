// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"

	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// TestProbeReadinessCallsReadyCheckWithANilRequest pins the adaptation
// between healthz's signature and IdentityService.Ready's.
func TestProbeReadinessCallsReadyCheckWithANilRequest(t *testing.T) {
	reconciler := &agent.NodeReconciler{}

	ready := probeReadiness(reconciler)

	err := ready()
	if err == nil {
		t.Fatal("reported ready before any reconcile had completed; kubelet would " +
			"route work to a node that has not established it can serve")
	}

	// The REASON has to travel, not just the failure. The whole
	// argument is that a plugin refusing to serve must be able to explain
	// itself, and IdentityService.Probe formats this message into the
	// FailedPrecondition it returns — so an adapter that collapsed the
	// error to a bare sentinel would leave an operator with "not ready"
	// and nothing else.
	if err.Error() == "" {
		t.Fatal("the readiness error carries no message")
	}
}

// TestNodeCSIServerAdvertisesNodeCapabilitiesOnly pins which capability
// set the node agent's own socket advertises, and that no
// ControllerServer is registered on it.
func TestNodeCSIServerAdvertisesNodeCapabilitiesOnly(t *testing.T) {
	reconciler := &agent.NodeReconciler{}

	server := nodeCSIServer("unix:///csi/csi.sock", nil, nil, nil, nil, "worker-1", "/", reconciler)

	identity, ok := server.Identity.(*localcsi.IdentityService)
	if !ok {
		t.Fatalf("Identity is %T, want *localcsi.IdentityService", server.Identity)
	}

	var services []csispec.PluginCapability_Service_Type
	for _, c := range identity.Capabilities {
		if s := c.GetService(); s != nil {
			services = append(services, s.GetType())
		}
	}

	if !slices.Contains(services, csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS) {
		t.Fatalf("node socket capabilities = %v, missing VOLUME_ACCESSIBILITY_CONSTRAINTS; "+
			"a CO would not treat accessible_topology as meaningful", services)
	}
	if slices.Contains(services, csispec.PluginCapability_Service_CONTROLLER_SERVICE) {
		t.Fatalf("node socket capabilities = %v, advertised CONTROLLER_SERVICE; no ControllerServer "+
			"is registered on this socket, so a CO could act on a lie", services)
	}

	// The same lie, from the other side: even if the capability list
	// were somehow right, a non-nil Controller would mean this socket
	// actually serves controller RPCs it has no business serving.
	if server.Controller != nil {
		t.Fatal("Server.Controller is non-nil; this socket never registers a ControllerServer " +
			"and must not claim to serve one")
	}
}
