// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
)

// NodeGetCapabilities lists the RPCs this service implements.
func (n *Node) NodeGetCapabilities(
	context.Context, *csispec.NodeGetCapabilitiesRequest,
) (*csispec.NodeGetCapabilitiesResponse, error) {
	rpcs := []csispec.NodeServiceCapability_RPC_Type{
		csispec.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csispec.NodeServiceCapability_RPC_EXPAND_VOLUME,
		csispec.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP,
	}

	capabilities := make([]*csispec.NodeServiceCapability, 0, len(rpcs))
	for _, rpc := range rpcs {
		capabilities = append(capabilities, &csispec.NodeServiceCapability{
			Type: &csispec.NodeServiceCapability_Rpc{
				Rpc: &csispec.NodeServiceCapability_RPC{Type: rpc},
			},
		})
	}
	return &csispec.NodeGetCapabilitiesResponse{Capabilities: capabilities}, nil
}
