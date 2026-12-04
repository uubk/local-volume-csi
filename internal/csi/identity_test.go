// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"slices"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIdentityGetPluginInfoReportsTheDriverName(t *testing.T) {
	svc := &IdentityService{Capabilities: ControllerPluginCapabilities()}

	got, err := svc.GetPluginInfo(context.Background(), &csispec.GetPluginInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetName() != DriverName {
		t.Fatalf("GetPluginInfo name = %q, want %q", got.GetName(), DriverName)
	}
	// kubelet rejects an empty vendor version, so this must never be
	// silently blank in a build that forgot the ldflag.
	if got.GetVendorVersion() == "" {
		t.Fatal("GetPluginInfo returned an empty vendor version")
	}
}

func TestControllerPluginCapabilities(t *testing.T) {
	var services []csispec.PluginCapability_Service_Type
	var expansions []csispec.PluginCapability_VolumeExpansion_Type

	for _, c := range ControllerPluginCapabilities() {
		if s := c.GetService(); s != nil {
			services = append(services, s.GetType())
		}
		if e := c.GetVolumeExpansion(); e != nil {
			expansions = append(expansions, e.GetType())
		}
	}

	wantServices := map[csispec.PluginCapability_Service_Type]bool{
		csispec.PluginCapability_Service_CONTROLLER_SERVICE:               true,
		csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS: true,
	}
	if len(services) != len(wantServices) {
		t.Fatalf("service capabilities = %v, want exactly %v", services, wantServices)
	}
	for _, s := range services {
		if !wantServices[s] {
			t.Fatalf("unexpected service capability %v", s)
		}
	}

	// VOLUME_ACCESSIBILITY_CONSTRAINTS is what makes the CO pass
	// accessibility_requirements and honour accessible_topology, which is
	// the entire mechanism pinning a pod to the node holding its data.
	//Dropping it does not fail loudly — volumes simply stop
	// being node-affine — so it is asserted by name against what the
	// function actually returned, not against the table above.
	if !slices.Contains(services, csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS) {
		t.Fatal("VOLUME_ACCESSIBILITY_CONSTRAINTS must be advertised")
	}

	if len(expansions) != 1 || expansions[0] != csispec.PluginCapability_VolumeExpansion_ONLINE {
		t.Fatalf("volume expansion capabilities = %v, want exactly [ONLINE]", expansions)
	}
}

func TestIdentityProbeReportsNotReady(t *testing.T) {
	// The wrong implementation this pins is one that ignores Ready and
	// always answers ready:true. A plugin that lies here is invisible:
	// The process must stay ALIVE and refuse to serve,
	// so "alive" and "ready" are deliberately different answers.
	svc := &IdentityService{
		Capabilities: ControllerPluginCapabilities(),
		Ready:        func() error { return errors.New("caches not synced") },
	}

	_, err := svc.Probe(context.Background(), &csispec.ProbeRequest{})
	if err == nil {
		t.Fatal("Probe succeeded while Ready reported a fault")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("Probe error code = %v, want FailedPrecondition", got)
	}
}

func TestIdentityProbeReportsReady(t *testing.T) {
	svc := &IdentityService{Capabilities: ControllerPluginCapabilities()}

	got, err := svc.Probe(context.Background(), &csispec.ProbeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetReady().GetValue() {
		t.Fatal("Probe with no Ready check reported not ready")
	}
}

// TestNodePluginCapabilities pins what the NODE endpoint advertises, and
// the absence is the load-bearing half.
func TestNodePluginCapabilities(t *testing.T) {
	var services []csispec.PluginCapability_Service_Type
	var expansions []csispec.PluginCapability_VolumeExpansion_Type

	for _, c := range NodePluginCapabilities() {
		if s := c.GetService(); s != nil {
			services = append(services, s.GetType())
		}
		if e := c.GetVolumeExpansion(); e != nil {
			expansions = append(expansions, e.GetType())
		}
	}

	if len(services) != 1 ||
		services[0] != csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS {
		t.Fatalf("node service capabilities = %v, want exactly "+
			"[VOLUME_ACCESSIBILITY_CONSTRAINTS]", services)
	}
	if slices.Contains(services, csispec.PluginCapability_Service_CONTROLLER_SERVICE) {
		t.Fatal("the node endpoint advertised CONTROLLER_SERVICE; no ControllerServer " +
			"is registered on that socket")
	}

	// The volume-expansion capability belongs to the CONTROLLER endpoint,
	// which is where external-resizer reads it. Advertising ONLINE here
	// too would be harmless-looking and wrong: this endpoint has no
	// ControllerExpandVolume to back it.
	if len(expansions) != 0 {
		t.Fatalf("node volume expansion capabilities = %v, want none", expansions)
	}
}
