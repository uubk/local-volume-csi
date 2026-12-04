// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// IdentityService answers the three RPCs every CSI plugin must serve.
type IdentityService struct {
	csispec.UnimplementedIdentityServer

	Capabilities []*csispec.PluginCapability

	// Ready gates Probe. A nil Ready means always ready.
	Ready func() error
}

// pluginService wraps a service capability. Shared by both lists so the
// two cannot disagree about the shape of the message, only about its
// contents.
func pluginService(t csispec.PluginCapability_Service_Type) *csispec.PluginCapability {
	return &csispec.PluginCapability{
		Type: &csispec.PluginCapability_Service_{
			Service: &csispec.PluginCapability_Service{Type: t},
		},
	}
}

// ControllerPluginCapabilities is what the controller process advertises.
func ControllerPluginCapabilities() []*csispec.PluginCapability {
	return []*csispec.PluginCapability{
		pluginService(csispec.PluginCapability_Service_CONTROLLER_SERVICE),
		pluginService(csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS),
		{
			Type: &csispec.PluginCapability_VolumeExpansion_{
				VolumeExpansion: &csispec.PluginCapability_VolumeExpansion{
					Type: csispec.PluginCapability_VolumeExpansion_ONLINE,
				},
			},
		},
	}
}

// NodePluginCapabilities is what the node process advertises.
func NodePluginCapabilities() []*csispec.PluginCapability {
	return []*csispec.PluginCapability{
		pluginService(csispec.PluginCapability_Service_VOLUME_ACCESSIBILITY_CONSTRAINTS),
	}
}

func (s *IdentityService) GetPluginInfo(
	context.Context, *csispec.GetPluginInfoRequest,
) (*csispec.GetPluginInfoResponse, error) {
	return &csispec.GetPluginInfoResponse{
		Name:          DriverName,
		VendorVersion: Version,
	}, nil
}

func (s *IdentityService) GetPluginCapabilities(
	context.Context, *csispec.GetPluginCapabilitiesRequest,
) (*csispec.GetPluginCapabilitiesResponse, error) {
	return &csispec.GetPluginCapabilitiesResponse{Capabilities: s.Capabilities}, nil
}

func (s *IdentityService) Probe(
	context.Context, *csispec.ProbeRequest,
) (*csispec.ProbeResponse, error) {
	if s.Ready != nil {
		if err := s.Ready(); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "plugin is not ready: %v", err)
		}
	}
	return &csispec.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
