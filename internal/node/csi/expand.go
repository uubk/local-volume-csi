// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// NodeExpandVolume confirms that an expansion the controller admitted
// has actually taken effect on this node.
func (n *Node) NodeExpandVolume(
	ctx context.Context, req *csispec.NodeExpandVolumeRequest,
) (*csispec.NodeExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_path is required")
	}

	volume, err := n.ownedVolume(ctx, req.GetVolumeId())
	if err != nil {
		return nil, err
	}

	// A capacity_range above spec.requestedBytes
	// means step 2 never happened — a CO that skipped
	// ControllerExpandVolume — and no amount of waiting fixes it.
	// Folding this into the wait below would reintroduce exactly the
	// hang this check exists to prevent, with a different cause.
	if wanted := req.GetCapacityRange().GetRequiredBytes(); wanted > volume.Spec.RequestedBytes {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %q is provisioned for %d bytes but node expansion was asked for "+
				"%d; ControllerExpandVolume has not admitted this size",
			volume.Name, volume.Spec.RequestedBytes, wanted)
	}

	ready, err := n.waitForGeneration(ctx, volume.Name)
	if err != nil {
		return nil, err
	}

	// What the CR actually holds, not what the request asked for.
	// Echoing the request would report a size the volume does not have
	// if the two ever disagreed.
	return &csispec.NodeExpandVolumeResponse{CapacityBytes: ready.Spec.RequestedBytes}, nil
}

// waitForGeneration blocks until the node agent has processed the
// volume's current spec revision and succeeded.
func (n *Node) waitForGeneration(ctx context.Context, name string) (*v1alpha1.LocalVolume, error) {
	// kubelet always sets a deadline; expandTimeout is the backstop for
	// callers that do not, and must never override one they did set.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, n.expandTimeout())
		defer cancel()
	}

	ticker := time.NewTicker(n.pollInterval())
	defer ticker.Stop()

	for {
		var volume v1alpha1.LocalVolume
		if err := n.Client.Get(ctx, client.ObjectKey{Name: name}, &volume); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, status.Errorf(codes.Internal, "reading volume %q: %v", name, err)
			}
			// Deleted underneath us — an admin, or a DeleteVolume that
			// raced this call. Aborted asks the CO to retry the whole
			// operation, which is the honest answer: we no longer know
			// what happened to it.
			return nil, status.Errorf(codes.Aborted, "volume %q disappeared while expanding", name)
		}

		switch {
		case volume.Status.Phase == v1alpha1.VolumePhaseFailed:
			// Terminal. Waiting out the deadline would turn
			// a clear, actionable fault into an opaque timeout.
			reason, message := "Failed", "see the volume's Ready condition"
			if ready := meta.FindStatusCondition(volume.Status.Conditions, agent.ConditionReady); ready != nil {
				reason, message = ready.Reason, ready.Message
			}
			return nil, status.Errorf(codes.FailedPrecondition,
				"volume %q is Failed (%s): %s", name, reason, message)

		case volume.Status.ObservedGeneration >= volume.Generation &&
			(volume.Status.Phase == v1alpha1.VolumePhaseReady ||
				// Retained is derived from Ready by the node agent itself
				// (see publish.go's gate for the argument).
				// Orphaned keeps waiting (publish.go's gate
				// carries the argument).
				volume.Status.Phase == v1alpha1.VolumePhaseRetained):
			return &volume, nil
		}

		select {
		case <-ctx.Done():
			return nil, status.Errorf(codes.DeadlineExceeded,
				"volume %q did not converge on generation %d (observed %d, phase %q)",
				name, volume.Generation, volume.Status.ObservedGeneration, volume.Status.Phase)
		case <-ticker.C:
		}
	}
}
