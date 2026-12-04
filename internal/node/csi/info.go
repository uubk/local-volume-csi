// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// NodeGetInfo reports who this node is.
func (n *Node) NodeGetInfo(
	ctx context.Context, _ *csispec.NodeGetInfoRequest,
) (*csispec.NodeGetInfoResponse, error) {
	identity, pools, err := n.nodeContext(ctx)
	if err != nil {
		// Failing registration is the correct outcome, not a harsh one.
		// A node that cannot serve must stay ALIVE and
		// refuse, so the pod remains up with the reason on it rather
		// than registering and then failing every mount with something
		// that looks like a kubelet problem.
		return nil, status.Errorf(codes.FailedPrecondition,
			"cannot resolve this node's identity: %v", err)
	}

	return &csispec.NodeGetInfoResponse{
		// The Kubernetes object NAME. The asymmetry with
		// AccessibleTopology below is deliberate and both halves are
		// design text: one place says node_id is the node name, another says the
		// topology segment carries the identity.
		NodeId: identity.NodeName,

		// What external-provisioner writes into PV.spec.nodeAffinity,
		// and what the scheduler's VolumeBinding plugin filters on at
		// every attempt. A wrong key here does not fail loudly: it
		// produces a PV every node satisfies.
		AccessibleTopology: &csispec.Topology{
			Segments: map[string]string{identity.Key: identity.NodeID},
		},

		MaxVolumesPerNode: maxVolumesPerNode(pools),
	}, nil
}

// nodeContext resolves this node's identity and the pools assigned to it.
func (n *Node) nodeContext(ctx context.Context) (
	*agent.Identity, []v1alpha1.LocalVolumePool, error,
) {
	var node corev1.Node
	if err := n.APIReader.Get(ctx, client.ObjectKey{Name: n.NodeName}, &node); err != nil {
		return nil, nil, fmt.Errorf("reading own Node %q: %w", n.NodeName, err)
	}

	var poolList v1alpha1.LocalVolumePoolList
	if err := n.Client.List(ctx, &poolList); err != nil {
		return nil, nil, fmt.Errorf("listing pools: %w", err)
	}
	selected := pools.Select(poolList.Items, node.Labels)

	key, err := agent.IdentityKeyFor(selected)
	if err != nil {
		return nil, nil, err
	}
	identity, err := agent.ResolveIdentity(&node, key)
	if err != nil {
		return nil, nil, err
	}
	return identity, selected, nil
}

// ownedVolume reads a volume and confirms it belongs to this node.
func (n *Node) ownedVolume(ctx context.Context, volumeID string) (*v1alpha1.LocalVolume, error) {
	var volume v1alpha1.LocalVolume
	if err := n.Client.Get(ctx, client.ObjectKey{Name: volumeID}, &volume); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %q does not exist", volumeID)
		}
		return nil, status.Errorf(codes.Internal, "reading volume %q: %v", volumeID, err)
	}

	identity, _, err := n.nodeContext(ctx)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"cannot resolve this node's identity: %v", err)
	}
	if volume.Spec.NodeID != identity.NodeID {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %q belongs to node %q, but this node's identity is %q; "+
				"the data exists on exactly one node and does not move",
			volumeID, volume.Spec.NodeID, identity.NodeID)
	}
	return &volume, nil
}

// maxVolumesPerNode sums the per-pool ceilings.
func maxVolumesPerNode(pools []v1alpha1.LocalVolumePool) int64 {
	if len(pools) == 0 {
		return 0
	}
	var total int64
	for _, pool := range pools {
		if pool.Spec.MaxVolumesPerNode <= 0 {
			return 0
		}
		total += int64(pool.Spec.MaxVolumesPerNode)
	}
	return total
}
