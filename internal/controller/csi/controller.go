// SPDX-License-Identifier: Apache-2.0

// Package csi implements the CSI Controller service.
package csi

import (
	"context"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Defaults for Controller's knobs. Each is exported so cmd/controller can
// state it in a flag's help text rather than duplicating the number.
const (
	// DefaultVolumeSize is used when CreateVolume receives no
	// capacity_range. Unreachable through Kubernetes, where
	// external-provisioner always sets it from the PVC; reachable from a
	// CO that omits it, where the CSI spec leaves the size to the plugin.
	DefaultVolumeSize = 1 << 30

	// DefaultProvisionTimeout caps the wait for the node agent when the
	// caller supplied no deadline of its own. external-provisioner always
	// sets one (--timeout, 15s by default), so this exists for callers
	// that do not.
	DefaultProvisionTimeout = 60 * time.Second

	// DefaultPollInterval is how often a convergence wait re-reads the
	// CR. It reads through the manager's cache, so this is a local map
	// lookup rather than an API call.
	DefaultPollInterval = 100 * time.Millisecond

	// DefaultNodeStatusMaxAge is how old LocalVolumeNode.status.observedAt
	// may be before the node counts as not reporting, which the capacity check
	// step 3 treats exactly like an absent status: ResourceExhausted, so
	// the volume goes somewhere else.
	DefaultNodeStatusMaxAge = 3 * time.Minute
)

// Controller is the CSI Controller service.
type Controller struct {
	csispec.UnimplementedControllerServer

	// Client is the manager's cached client. It backs everything except
	// the admission decision: LocalVolume writes and the convergence
	// waits, LocalVolumePool and Node lookups, and GetCapacity.
	Client client.Client

	// APIReader is uncached. It answers what a lagging cache would get wrong:
	// whether a volume fits, and whether a LocalVolume the cache does not have
	// is really gone.
	APIReader client.Reader

	// bookings serialises admitting a volume and writing it, per node.
	bookings nodeLocks

	DefaultVolumeSize int64
	ProvisionTimeout  time.Duration
	PollInterval      time.Duration
	NodeStatusMaxAge  time.Duration

	// Now is time.Now, overridable so staleness can be tested without
	// sleeping. metav1.Time serialises at whole-second precision, so a
	// test that tried to age a status by sleeping would need to sleep for
	// minutes.
	Now func() time.Time
}

func (c *Controller) defaultVolumeSize() int64 {
	if c.DefaultVolumeSize > 0 {
		return c.DefaultVolumeSize
	}
	return DefaultVolumeSize
}

func (c *Controller) provisionTimeout() time.Duration {
	if c.ProvisionTimeout > 0 {
		return c.ProvisionTimeout
	}
	return DefaultProvisionTimeout
}

func (c *Controller) pollInterval() time.Duration {
	if c.PollInterval > 0 {
		return c.PollInterval
	}
	return DefaultPollInterval
}

func (c *Controller) nodeStatusMaxAge() time.Duration {
	if c.NodeStatusMaxAge > 0 {
		return c.NodeStatusMaxAge
	}
	return DefaultNodeStatusMaxAge
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ControllerGetCapabilities lists the RPCs this service implements.
func (c *Controller) ControllerGetCapabilities(
	context.Context, *csispec.ControllerGetCapabilitiesRequest,
) (*csispec.ControllerGetCapabilitiesResponse, error) {
	rpcs := []csispec.ControllerServiceCapability_RPC_Type{
		csispec.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csispec.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csispec.ControllerServiceCapability_RPC_GET_CAPACITY,
	}

	capabilities := make([]*csispec.ControllerServiceCapability, 0, len(rpcs))
	for _, rpc := range rpcs {
		capabilities = append(capabilities, &csispec.ControllerServiceCapability{
			Type: &csispec.ControllerServiceCapability_Rpc{
				Rpc: &csispec.ControllerServiceCapability_RPC{Type: rpc},
			},
		})
	}
	return &csispec.ControllerGetCapabilitiesResponse{Capabilities: capabilities}, nil
}
