// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// ControllerExpandVolume grows one volume's request.
func (c *Controller) ControllerExpandVolume(
	ctx context.Context, req *csispec.ControllerExpandVolumeRequest,
) (*csispec.ControllerExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	// Checked explicitly rather than relying on the getter's zero value:
	// GetCapacityRange().GetRequiredBytes() on a nil range is 0, which
	// would then read as a shrink to nothing.
	if req.GetCapacityRange() == nil {
		return nil, status.Error(codes.InvalidArgument, "capacity_range is required")
	}
	wanted := req.GetCapacityRange().GetRequiredBytes()

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: req.GetVolumeId()}, &volume); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.GetVolumeId())
		}
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", req.GetVolumeId(), err)
	}

	current := volume.Spec.RequestedBytes

	if wanted < current {
		// XFS can grow online and can NEVER shrink, and Kubernetes
		// forbids a shrinking PVC at the API level anyway.
		return nil, status.Errorf(codes.InvalidArgument,
			"volume %q cannot shrink from %d to %d bytes", volume.Name, current, wanted)
	}
	if wanted == current {
		// external-resizer retries, and a retry that arrives after the
		// patch landed must not read as a shrink.
		return &csispec.ControllerExpandVolumeResponse{
			CapacityBytes:         current,
			NodeExpansionRequired: true,
		}, nil
	}

	// Re-check pool capacity for the DELTA, not the
	// whole volume. The existing reservation is already counted in
	// allocatedBytes, so charging the full new size would refuse
	// expansions that fit.
	delta := v1alpha1.ReservationFor(wanted, volume.Spec.OvercommitPercent) -
		v1alpha1.ReservationFor(current, volume.Spec.OvercommitPercent)

	key, err := c.identityKeyForVolume(ctx, &volume)
	if err != nil {
		return nil, err
	}
	node, err := c.nodeCarrying(ctx, key, volume.Spec.NodeID)
	if err != nil {
		return nil, err
	}
	// FailedPrecondition for a shortfall, not ResourceExhausted: an expansion
	// is bound to the node this volume already lives on, so no other node can
	// serve it and an operator must grow the pool.
	release, err := c.reserve(ctx, admission{
		node: node, poolName: volume.Spec.PoolName, reservationBytes: delta,
		shortfallCode: codes.FailedPrecondition,
	})
	if err != nil {
		return nil, err
	}
	volume.Spec.RequestedBytes = wanted
	err = c.Client.Update(ctx, &volume)
	release()
	if err != nil {
		if apierrors.IsConflict(err) {
			// Another writer won. external-resizer retries, and the retry
			// re-reads -- Aborted is the code that asks for exactly that.
			return nil, status.Errorf(codes.Aborted,
				"volume %q changed while expanding: %v", volume.Name, err)
		}
		return nil, status.Errorf(codes.Internal, "patching volume %q: %v", volume.Name, err)
	}

	log.FromContext(ctx).V(1).Info("expanded volume",
		"volume", volume.Name, "from", current, "to", wanted, "reservationDelta", delta)

	return &csispec.ControllerExpandVolumeResponse{
		CapacityBytes: wanted,
		// Always true. The node agent applies the new bhard, and kubelet
		// must call NodeExpandVolume to confirm it before clearing
		// FileSystemResizePending.
		NodeExpansionRequired: true,
	}, nil
}

// identityKeyForVolume resolves the identity key a volume's pool uses.
func (c *Controller) identityKeyForVolume(
	ctx context.Context, volume *v1alpha1.LocalVolume,
) (string, error) {
	var pool v1alpha1.LocalVolumePool
	switch err := c.Client.Get(ctx, client.ObjectKey{Name: volume.Spec.PoolName}, &pool); {
	case apierrors.IsNotFound(err):
		return pools.DefaultNodeIdentityKey, nil
	case err != nil:
		return "", status.Errorf(codes.Internal,
			"reading pool %q for volume %q: %v", volume.Spec.PoolName, volume.Name, err)
	}
	return pools.KeyFor(&pool), nil
}
