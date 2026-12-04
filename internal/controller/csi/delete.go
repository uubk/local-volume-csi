// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// DeleteVolume removes one volume.
func (c *Controller) DeleteVolume(
	ctx context.Context, req *csispec.DeleteVolumeRequest,
) (*csispec.DeleteVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: req.GetVolumeId()}, &volume); err != nil {
		if apierrors.IsNotFound(err) {
			// Already gone. CSI requires DeleteVolume to be idempotent,
			// and external-provisioner retries, so a second call must
			// succeed rather than report NotFound.
			return &csispec.DeleteVolumeResponse{}, nil
		}
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", req.GetVolumeId(), err)
	}

	// Preconditions on the UID, so a retry that arrives after the volume
	// was deleted AND a new one created under the same name cannot delete
	// the new one. The handle is pvc-<uid> so reuse is not expected, but
	// the guard costs one field and the failure it prevents is data loss.
	if volume.DeletionTimestamp == nil {
		err := c.Client.Delete(ctx, &volume, client.Preconditions{UID: &volume.UID})
		if err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) {
				return nil, status.Errorf(codes.Aborted,
					"volume %q changed while being deleted: %v", req.GetVolumeId(), err)
			}
			// A ValidatingWebhookConfiguration may refuse this while the
			// backing PV is Bound, Available, or Pending with a claimRef
			// already attached. That
			// refusal is correct and must reach the caller rather than
			// being retried into a loop.
			return nil, status.Errorf(codes.FailedPrecondition,
				"deleting volume %q: %v", req.GetVolumeId(), err)
		}
	}

	if err := c.waitForGone(ctx, req.GetVolumeId()); err != nil {
		return nil, err
	}

	log.FromContext(ctx).V(1).Info("deleted volume", "volume", req.GetVolumeId())
	return &csispec.DeleteVolumeResponse{}, nil
}

// waitForGone blocks until the object no longer exists.
func (c *Controller) waitForGone(ctx context.Context, name string) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.provisionTimeout())
		defer cancel()
	}

	ticker := time.NewTicker(c.pollInterval())
	defer ticker.Stop()

	for {
		var volume v1alpha1.LocalVolume
		switch err := c.Client.Get(ctx, client.ObjectKey{Name: name}, &volume); {
		case apierrors.IsNotFound(err):
			return nil
		case err != nil:
			return status.Errorf(codes.Internal, "reading volume %q: %v", name, err)
		}

		select {
		case <-ctx.Done():
			// The deletion timestamp is set and the finalizer is held, so
			// the agent finishes the moment the node returns. A retry
			// finds the same state and waits again, which is the
			// required behaviour: block, do not lie.
			return status.Errorf(codes.DeadlineExceeded,
				"volume %q is still being released by node %q; deletion blocks until the "+
					"node confirms the directory is gone", name, volume.Spec.NodeID)
		case <-ticker.C:
		}
	}
}
