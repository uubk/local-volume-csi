// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
)

// ValidateVolumeCapabilities reports whether an existing volume can serve
// a capability set.
func (c *Controller) ValidateVolumeCapabilities(
	ctx context.Context, req *csispec.ValidateVolumeCapabilitiesRequest,
) (*csispec.ValidateVolumeCapabilitiesResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume_capabilities is required")
	}

	// The volume must exist. Answering from the capability set alone
	// would confirm capabilities for a volume that was deleted, which is
	// the difference between "yes, that works" and "yes, that would have
	// worked".
	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: req.GetVolumeId()}, &volume); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.GetVolumeId())
		}
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", req.GetVolumeId(), err)
	}

	if err := localcsi.ValidateVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return &csispec.ValidateVolumeCapabilitiesResponse{
			Message: status.Convert(err).Message(),
		}, nil
	}

	return &csispec.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csispec.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeCapabilities: req.GetVolumeCapabilities(),
		},
	}, nil
}
