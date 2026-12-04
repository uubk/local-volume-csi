// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// GetCapacity reports what the scheduler may still place on a node.
func (c *Controller) GetCapacity(
	ctx context.Context, req *csispec.GetCapacityRequest,
) (*csispec.GetCapacityResponse, error) {
	// Both are optional. csi-sanity sends an entirely empty request, and
	// the CSI spec makes both fields optional -- an absent topology means
	// "report the total", not "reject this".
	poolName := req.GetParameters()[ParamPool]

	nodes, err := c.nodesForCapacity(ctx, poolName, req.GetAccessibleTopology())
	if err != nil {
		return nil, err
	}

	var total, largest int64
	for _, node := range nodes {
		available := c.availableOn(ctx, node, poolName)
		total += available
		if available > largest {
			largest = available
		}
	}

	return &csispec.GetCapacityResponse{
		AvailableCapacity: total,

		// Reported assuming overcommitPercent 100 even where
		// higher factors are permitted. At 100 the reservation EQUALS the
		// request, which is why this is the same number rather than a
		// scaled one -- that identity is where the assumption lives, so
		// do not "simplify" it away.
		MaximumVolumeSize: wrapperspb.Int64(largest),
	}, nil
}

// nodesForCapacity resolves the request's topology to the nodes to
// report on.
func (c *Controller) nodesForCapacity(
	ctx context.Context, poolName string, topology *csispec.Topology,
) ([]*corev1.Node, error) {
	var all corev1.NodeList
	if err := c.Client.List(ctx, &all); err != nil {
		return nil, status.Errorf(codes.Internal, "listing nodes: %v", err)
	}

	var out []*corev1.Node
	for i := range all.Items {
		node := &all.Items[i]
		if topology != nil && !nodeMatchesSegment(node, topology.GetSegments()) {
			continue
		}
		out = append(out, node)
	}
	return out, nil
}

// nodeMatchesSegment reports whether a node satisfies every label in a
// topology segment.
func nodeMatchesSegment(node *corev1.Node, segments map[string]string) bool {
	for key, value := range segments {
		if node.Labels[key] != value {
			return false
		}
	}
	return true
}

// availableOn is one node's allocatable capacity, or zero.
func (c *Controller) availableOn(ctx context.Context, node *corev1.Node, poolName string) int64 {
	var observed v1alpha1.LocalVolumeNode
	if err := c.Client.Get(ctx, client.ObjectKey{Name: node.Name}, &observed); err != nil {
		// NotFound and a transport fault are folded together on purpose:
		// both mean "we cannot say this node has room", and zero is the
		// answer to that.
		return 0
	}

	// One unusable pool makes the whole node NotReady, and a
	// NotReady node still advertises whatever its last good publication
	// reported -- which is exactly why the number alone must not be
	// trusted here.
	ready := meta.FindStatusCondition(observed.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		return 0
	}

	// Stale counts as unusable, for the same reason it does in admit. An
	// agent that dies leaves its Node object behind, so the
	// LocalVolumeNode is NOT garbage collected -- the
	// ownerReference is on the Node, not on the agent -- and its final
	// Ready: True condition and capacity figure stand indefinitely.
	if age := c.now().Sub(observed.Status.ObservedAt.Time); age > c.nodeStatusMaxAge() {
		return 0
	}

	if poolName != "" {
		pool := findPoolStatus(observed.Status.Pools, poolName)
		if pool == nil {
			return 0
		}
		return pool.AllocatableBytes
	}

	// No pool named: the node's own rollup, which already deduplicates by
	// filesystemID and caps each filesystem's claimed headroom at what
	// that filesystem actually has free.
	return observed.Status.AllocatableBytes
}
