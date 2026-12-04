// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// internal/node/volumefs duplicates two things this package also gets from
// api/v1alpha1: ProjectIDRange, and the "Releasing" phase string. That is
// deliberate — it is what keeps the filesystem half of a volume's
// lifecycle free of Kubernetes types, so it can be reasoned about and
// tested without an apiserver anywhere near it.

// projectIDRange converts one pool's allocatable range.
func projectIDRange(r v1alpha1.ProjectIDRange) volumefs.ProjectIDRange {
	return volumefs.ProjectIDRange{Start: r.Start, End: r.End}
}

// managedRanges is every range this node may allocate from. It is what
// SyncProjectFiles drops in-range lines by and preserves foreign lines
// against: dropping by range rather than by "IDs we currently hold" is
// what lets a deleted volume's stale line disappear.
func managedRanges(pools []v1alpha1.LocalVolumePool) []volumefs.ProjectIDRange {
	ranges := make([]volumefs.ProjectIDRange, 0, len(pools))
	for _, pool := range pools {
		ranges = append(ranges, projectIDRange(pool.Spec.ProjectIDRange))
	}
	return ranges
}

// descriptorClaim converts the claim the controller supplied into the
// descriptor's form.
func descriptorClaim(volume *v1alpha1.LocalVolume) *volumefs.Claim {
	if volume.Spec.Claim == nil {
		return nil
	}
	return &volumefs.Claim{
		Namespace: volume.Spec.Claim.Namespace,
		Name:      volume.Spec.Claim.Name,
	}
}
