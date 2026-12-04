// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"os"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// NodeGetVolumeStats reports a volume's consumption from the kernel's
// project-quota counters.
func (n *Node) NodeGetVolumeStats(
	ctx context.Context, req *csispec.NodeGetVolumeStatsRequest,
) (*csispec.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_path is required")
	}

	var volume v1alpha1.LocalVolume
	if err := n.Client.Get(ctx, client.ObjectKey{Name: req.GetVolumeId()}, &volume); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", req.GetVolumeId())
		}
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", req.GetVolumeId(), err)
	}

	// NotFound rather than InvalidArgument: CSI models "the volume is
	// not at that path" as a missing thing rather than a malformed
	// request, and csi-sanity asserts exactly that code.
	switch _, err := os.Stat(req.GetVolumePath()); {
	case os.IsNotExist(err):
		return nil, status.Errorf(codes.NotFound,
			"volume %q is not published at %s", volume.Name, req.GetVolumePath())
	case err != nil:
		return nil, status.Errorf(codes.Internal,
			"checking %s: %v", req.GetVolumePath(), err)
	}

	// Project 0 is not "no project": it is the filesystem's unstamped
	// remainder, so a quotactl for it returns a large and entirely
	// plausible number that has nothing to do with this volume.
	if volume.Status.ProjectID == 0 {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %q has no project ID yet (phase %q); usage is unavailable until "+
				"the node agent has provisioned it", volume.Name, volume.Status.Phase)
	}

	// The POOL's path, not the volume's: quotactl_fd resolves the
	// project purely from its ID, scoped to whichever filesystem the fd
	// is open on, so the path names the FILESYSTEM. It is the same rule
	// ApplyLimits states and the same one the agent's reconciler
	// follows.
	var pool v1alpha1.LocalVolumePool
	if err := n.Client.Get(ctx, client.ObjectKey{Name: volume.Spec.PoolName}, &pool); err != nil {
		if apierrors.IsNotFound(err) {
			// the pool-deletion guard belongs to the admission
			// 11's webhook, which does not exist yet, so this is
			// reachable today. Failing loudly beats reading another
			// filesystem's quota context and reporting the answer as
			// this volume's.
			return nil, status.Errorf(codes.FailedPrecondition,
				"pool %q, which volume %q belongs to, no longer exists; usage is read "+
					"against the pool's filesystem", volume.Spec.PoolName, volume.Name)
		}
		return nil, status.Errorf(codes.Internal,
			"reading pool %q: %v", volume.Spec.PoolName, err)
	}

	usage, err := n.FS.ReadUsage(n.hostPath(pool.Spec.Path), volume.Status.ProjectID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	return &csispec.NodeGetVolumeStatsResponse{Usage: []*csispec.VolumeUsage{
		volumeUsage(csispec.VolumeUsage_BYTES, int64(usage.BlockBytes), volume.Spec.RequestedBytes),
		volumeUsage(csispec.VolumeUsage_INODES, int64(usage.InodeCount), volume.Status.InodeLimit),
	}}, nil
}

// volumeUsage builds one axis of the response.
func volumeUsage(unit csispec.VolumeUsage_Unit, used, total int64) *csispec.VolumeUsage {
	available := total - used
	if available < 0 {
		available = 0
	}
	return &csispec.VolumeUsage{Unit: unit, Used: used, Total: total, Available: available}
}
