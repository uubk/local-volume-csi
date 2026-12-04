// SPDX-License-Identifier: Apache-2.0

package csi

import (
	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// supportedAccessModes is the access mode list, expressed in CSI's
// vocabulary. It lives here rather than in either service because both
// apply it: the controller to CreateVolume's set, the node service to
// NodePublishVolume's single capability.
var supportedAccessModes = map[csispec.VolumeCapability_AccessMode_Mode]bool{
	csispec.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:        true,
	csispec.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER: true,
}

// ValidateVolumeCapability reports whether this driver can serve one
// capability, returning an InvalidArgument error naming the problem.
func ValidateVolumeCapability(index int, capability *csispec.VolumeCapability) error {
	// A block volume cannot be served at all: what we hand a pod is a
	// bind mount of a directory, and block volumes are an
	// explicit v1 non-goal.
	if capability.GetBlock() != nil {
		return status.Errorf(codes.InvalidArgument,
			"volume capability %d requests block access; this driver serves "+
				"Filesystem volumes only", index)
	}

	mode := capability.GetAccessMode().GetMode()
	if !supportedAccessModes[mode] {
		return status.Errorf(codes.InvalidArgument,
			"volume capability %d requests access mode %s; this driver supports "+
				"ReadWriteOnce and ReadWriteOncePod only, because the data exists "+
				"on exactly one node", index, mode)
	}
	return nil
}

// ValidateVolumeCapabilities reports whether this driver can serve every
// capability in the set.
func ValidateVolumeCapabilities(caps []*csispec.VolumeCapability) error {
	if len(caps) == 0 {
		return status.Error(codes.InvalidArgument, "no volume capabilities were provided")
	}
	for i, capability := range caps {
		if err := ValidateVolumeCapability(i, capability); err != nil {
			return err
		}
	}
	return nil
}
