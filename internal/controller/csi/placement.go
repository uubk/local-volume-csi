// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"sort"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// Placement is the node a volume will live on.
type Placement struct {
	Pool *v1alpha1.LocalVolumePool

	// Node is the Kubernetes object. LocalVolumeNode is named after it,
	// because the ownerReference that garbage-collects that object must
	// reference the Node by name and UID.
	Node *corev1.Node

	// NodeID is the VALUE of IdentityKey on Node -- what
	// LocalVolume.spec.nodeID holds and what the agent matches on. Under
	// the default key it equals Node.Name; under a custom one it need
	// not, and everything downstream follows the identity rather than the
	// object name.
	NodeID      string
	IdentityKey string
}

// Topology is the segment external-provisioner writes into
// PV.spec.nodeAffinity, which the scheduler's VolumeBinding plugin
// filters on at every scheduling attempt. This is the hard guarantee that
// a pod lands on the node holding its data -- a wrong key
// here does not fail loudly, it produces a PV that every node satisfies.
func (p *Placement) Topology() *csispec.Topology {
	return &csispec.Topology{Segments: map[string]string{p.IdentityKey: p.NodeID}}
}

// resolvePlacement turns a StorageClass's pool and the CO's topology
// preference into the node a volume will live on.
func (c *Controller) resolvePlacement(
	ctx context.Context,
	poolName string,
	topology *csispec.TopologyRequirement,
	reservationBytes int64,
) (*Placement, error) {
	var pool v1alpha1.LocalVolumePool
	if err := c.Client.Get(ctx, client.ObjectKey{Name: poolName}, &pool); err != nil {
		if apierrors.IsNotFound(err) {
			// The StorageClass names a pool that does not exist. No node
			// can fix this and no reschedule will help, so it must reach
			// the PVC rather than become a silent retry loop.
			return nil, status.Errorf(codes.InvalidArgument,
				"StorageClass parameter %s names pool %q, which does not exist",
				ParamPool, poolName)
		}
		return nil, status.Errorf(codes.Internal, "reading pool %q: %v", poolName, err)
	}

	key := pools.KeyFor(&pool)

	nodeID, found := segmentValue(topology, key)
	if !found {
		// Two very different situations, and collapsing them would hide a
		// broken CO behind a legal one.
		if hasSegments(topology) {
			return nil, status.Errorf(codes.InvalidArgument,
				"no topology segment carries %q, which pool %q uses as its nodeIdentityKey; "+
					"the node service publishes that key in NodeGetInfo",
				key, poolName)
		}
		// No topology at all is a legal CSI request: the plugin may
		// choose. Unreachable through Kubernetes, where
		// WaitForFirstConsumer is mandatory.
		return c.chooseNode(ctx, &pool, key, reservationBytes)
	}

	node, err := c.nodeCarrying(ctx, key, nodeID)
	if err != nil {
		return nil, err
	}

	// Reachable in production: NodeGetInfo publishes
	// one topology segment per NODE, not per pool, so a node hosting only
	// some other pool satisfies the segment and still cannot serve this
	// StorageClass. Another node can, so route around.
	if !pools.HostsNode(&pool, node.Labels) {
		return nil, status.Errorf(codes.ResourceExhausted,
			"node %q does not host pool %q: the pool's nodeSelector %v does not match "+
				"the node's labels", node.Name, poolName, pool.Spec.NodeSelector)
	}

	return &Placement{Pool: &pool, Node: node, NodeID: nodeID, IdentityKey: key}, nil
}

// nodeCarrying finds the single Node whose identity label holds this
// value.
func (c *Controller) nodeCarrying(ctx context.Context, key, nodeID string) (*corev1.Node, error) {
	var nodes corev1.NodeList
	if err := c.Client.List(ctx, &nodes, client.MatchingLabels{key: nodeID}); err != nil {
		return nil, status.Errorf(codes.Internal, "listing nodes with %s=%s: %v", key, nodeID, err)
	}

	switch len(nodes.Items) {
	case 1:
		return &nodes.Items[0], nil

	case 0:
		// Most likely the node was deleted between the scheduler picking
		// it and this call. Another node can serve, so reschedule.
		return nil, status.Errorf(codes.ResourceExhausted,
			"no node carries %s=%s; the node may have been removed since scheduling", key, nodeID)

	default:
		// A split brain. Both agents would claim the same volumes against
		// different disks, so neither serves -- and provisioning into
		// that is worse than refusing. An operator must fix it.
		names := make([]string, 0, len(nodes.Items))
		for i := range nodes.Items {
			names = append(names, nodes.Items[i].Name)
		}
		sort.Strings(names)
		return nil, status.Errorf(codes.FailedPrecondition,
			"node identity %s=%s is claimed by %v; both agents would claim the same "+
				"volumes against different disks, so neither serves",
			key, nodeID, names)
	}
}

// chooseNode picks a node when the CO expressed no preference.
func (c *Controller) chooseNode(
	ctx context.Context, pool *v1alpha1.LocalVolumePool, key string, reservationBytes int64,
) (*Placement, error) {
	var nodes corev1.NodeList
	if err := c.Client.List(ctx, &nodes); err != nil {
		return nil, status.Errorf(codes.Internal, "listing nodes: %v", err)
	}

	type candidate struct {
		placement   *Placement
		allocatable int64
	}
	var candidates []candidate

	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !pools.HostsNode(pool, node.Labels) {
			continue
		}
		nodeID := node.Labels[key]
		if nodeID == "" {
			// No identity, so nothing can be provisioned here.
			//Skipped rather than errored: this is a
			// survey, and one unlabelled node must not veto the others.
			continue
		}
		allocatable := c.allocatableFor(ctx, node, pool.Name)
		if allocatable < reservationBytes {
			continue
		}
		candidates = append(candidates, candidate{
			placement:   &Placement{Pool: pool, Node: node, NodeID: nodeID, IdentityKey: key},
			allocatable: allocatable,
		})
	}

	if len(candidates) == 0 {
		return nil, status.Errorf(codes.ResourceExhausted,
			"no node hosting pool %q can back a reservation of %d bytes",
			pool.Name, reservationBytes)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].allocatable != candidates[j].allocatable {
			return candidates[i].allocatable > candidates[j].allocatable
		}
		return candidates[i].placement.Node.Name < candidates[j].placement.Node.Name
	})
	return candidates[0].placement, nil
}

// segmentValue returns the first value for key across preferred then
// requisite.
func segmentValue(topology *csispec.TopologyRequirement, key string) (string, bool) {
	for _, list := range [][]*csispec.Topology{topology.GetPreferred(), topology.GetRequisite()} {
		for _, segment := range list {
			if value, ok := segment.GetSegments()[key]; ok && value != "" {
				return value, true
			}
		}
	}
	return "", false
}

func hasSegments(topology *csispec.TopologyRequirement) bool {
	return len(topology.GetPreferred()) > 0 || len(topology.GetRequisite()) > 0
}
