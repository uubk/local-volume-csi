// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"errors"
	"os"
	"strconv"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	localcsi "github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// NodePublishVolume bind-mounts a volume's directory at kubelet's target
// path.
func (n *Node) NodePublishVolume(
	ctx context.Context, req *csispec.NodePublishVolumeRequest,
) (*csispec.NodePublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}
	capability := req.GetVolumeCapability()
	if capability == nil {
		return nil, status.Error(codes.InvalidArgument, "volume_capability is required")
	}
	// The same rules the controller applies to CreateVolume's set. Two
	// halves of one driver that disagreed about which access modes they
	// serve would admit volumes they then refuse to mount.
	if err := localcsi.ValidateVolumeCapability(0, capability); err != nil {
		return nil, err
	}

	if err := rejectMountFlags(capability); err != nil {
		return nil, err
	}

	mountGroup, hasMountGroup, err := mountGroupOf(capability)
	if err != nil {
		return nil, err
	}

	volume, err := n.ownedVolume(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}

	// Ready is the check, and it does more work than it looks like: it guarantees the
	// directory exists, the project ID is stamped and the quota is applied, so this RPC
	// re-derives none of them.
	if volume.Status.Phase != v1alpha1.VolumePhaseReady && volume.Status.Phase != v1alpha1.VolumePhaseRetained {
		reason, message := "", "no Ready condition is set"
		if ready := meta.FindStatusCondition(volume.Status.Conditions, agent.ConditionReady); ready != nil {
			reason, message = ready.Reason, ready.Message
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %q is in phase %q, not Ready (%s): %s",
			volume.Name, volume.Status.Phase, reason, message)
	}

	// Applied to the VOLUME's directory rather than the target: a bind
	// mount shares the inode, so the two are the same chmod, and doing
	// it on the source leaves the mode correct even if the mount below
	// fails.
	mode, err := volumefs.ApplyPublishMode(n.hostPath(volume.Spec.Path), mountGroup, hasMountGroup)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	// MkdirAll rather than Mkdir: kubelet creates the pod's volume directory but not
	// always the final element, and csi-sanity creates neither. Deliberately not behind
	// the Mounter seam — the matching os.Remove in NodeUnpublishVolume is the one that
	// must never become a recursive delete, and keeping the pair together keeps that
	// visible.
	if err := os.MkdirAll(target, targetDirMode); err != nil {
		return nil, status.Errorf(codes.Internal, "creating the target path %s: %v", target, err)
	}

	// Already mounted is a SUCCESS, not a second mount. Linux stacks bind mounts rather
	// than refusing them, so without this check two mounts exist where one unpublish
	// removes one, and the volume stays mounted after the pod is gone.
	mounted, err := n.Mounter.IsMountPoint(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if mounted {
		return &csispec.NodePublishVolumeResponse{}, nil
	}

	if err := n.Mounter.Mount(n.hostPath(volume.Spec.Path), target, req.GetReadonly()); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	log.FromContext(ctx).V(1).Info("published volume",
		"volume", volume.Name, "target", target, "mode", mode, "readOnly", req.GetReadonly())
	return &csispec.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts a target and removes it. It never deletes data.
func (n *Node) NodeUnpublishVolume(
	ctx context.Context, req *csispec.NodeUnpublishVolumeRequest,
) (*csispec.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	target := req.GetTargetPath()
	if target == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}

	// A loop, because Linux stacks bind mounts and a target published
	// twice by an older implementation needs more than one unmount.
	// Bounded, so a target that will not detach fails loudly rather than
	// spinning while kubelet waits.
	//
	// A filesystem that died under the pod cannot say whether the target is a
	// mount, and the pod stays Terminating until it is detached, so that answer
	// counts as "try". The loop still only ends once the target can be read and
	// is not a mount. Publish has no such exception: going ahead there could
	// stack a mount.
	unmounted := false
	for i := 0; i < maxUnmountAttempts; i++ {
		mounted, inspectErr := n.Mounter.IsMountPoint(target)
		if inspectErr != nil && !mount.IsCorrupted(inspectErr) {
			return nil, status.Errorf(codes.Internal, "%v", inspectErr)
		}
		if inspectErr == nil && !mounted {
			unmounted = true
			break
		}
		if err := n.Mounter.Unmount(target); err != nil {
			return nil, status.Errorf(codes.Internal, "%v", errors.Join(err, inspectErr))
		}
	}
	if !unmounted {
		return nil, status.Errorf(codes.Internal,
			"%s is still a mount point after %d unmount attempts; refusing to remove it",
			target, maxUnmountAttempts)
	}

	// os.Remove, NEVER os.RemoveAll: if the loop above did not actually detach the
	// mount, a recursive remove deletes the VOLUME'S DATA through the still-live bind
	// mount and returns success. rmdir fails with EBUSY in exactly that case, because
	// the path is a mount point, so kubelet retries and the data survives.
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return nil, status.Errorf(codes.Internal, "removing the target path %s: %v", target, err)
	}

	log.FromContext(ctx).V(1).Info("unpublished volume",
		"volume", req.GetVolumeId(), "target", target)
	return &csispec.NodeUnpublishVolumeResponse{}, nil
}

// rejectMountFlags refuses a non-empty MountVolume.mount_flags instead of silently
// dropping it. Some of these flags are security controls this driver never applies,
// so accepting the request would return success while quietly not enforcing what an
// admin believes is in force.
func rejectMountFlags(capability *csispec.VolumeCapability) error {
	flags := capability.GetMount().GetMountFlags()
	if len(flags) == 0 {
		return nil
	}
	return status.Errorf(codes.InvalidArgument,
		"mount_flags %v are not honoured by this driver; remove them from the "+
			"StorageClass's mountOptions", flags)
}

// mountGroupOf extracts the CSI VolumeMountGroup, reporting whether one was supplied.
// The field is a STRING and the empty string is the absence, which matters because
// group 0 is root and a legitimate fsGroup, so presence and value cannot be collapsed
// into `gid != 0`. The parse is 32-bit because chown(2) truncates a gid to 32 bits and
// treats 4294967295 as "leave unchanged"; Kubernetes validates fsGroup to the same
// non-negative int32 range, so kubelet never sends more.
func mountGroupOf(capability *csispec.VolumeCapability) (int64, bool, error) {
	raw := capability.GetMount().GetVolumeMountGroup()
	if raw == "" {
		return 0, false, nil
	}
	group, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return 0, false, status.Errorf(codes.InvalidArgument,
			"volume_mount_group %q is not a group id: %v", raw, err)
	}
	if group < 0 {
		return 0, false, status.Errorf(codes.InvalidArgument,
			"volume_mount_group %q is negative", raw)
	}
	return group, true, nil
}
