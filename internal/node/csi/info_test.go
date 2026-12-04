// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// TestNodeGetInfoSeparatesTheNodeNameFromTheIdentity is the whole reason
// this test uses a CUSTOM nodeIdentityKey.
func TestNodeGetInfoSeparatesTheNodeNameFromTheIdentity(t *testing.T) {
	const key = "topology.example.com/machine"

	pool := testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.NodeIdentityKey = key
	})
	node := testNode("worker-01", map[string]string{key: "rack7-slot2"})

	n := newTestNode(t, "worker-01", newFakeMounter(), pool, node)

	got, err := n.NodeGetInfo(context.Background(), &csispec.NodeGetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}

	if got.GetNodeId() != "worker-01" {
		t.Fatalf("node_id = %q, want the Kubernetes node name %q",
			got.GetNodeId(), "worker-01")
	}

	segments := got.GetAccessibleTopology().GetSegments()
	if len(segments) != 1 {
		t.Fatalf("accessible_topology = %v, want exactly one segment", segments)
	}
	if segments[key] != "rack7-slot2" {
		t.Fatalf("accessible_topology = %v, want {%s: rack7-slot2} — this segment is "+
			"what external-provisioner writes into PV.spec.nodeAffinity, and a wrong "+
			"key produces a PV every node satisfies", segments, key)
	}
}

// TestNodeGetInfoMaxVolumesPerNode is the aggregation rule.
func TestNodeGetInfoMaxVolumesPerNode(t *testing.T) {
	withMax := func(n int32) func(*v1alpha1.LocalVolumePool) {
		return func(p *v1alpha1.LocalVolumePool) { p.Spec.MaxVolumesPerNode = n }
	}

	cases := []struct {
		name    string
		pools   []*v1alpha1.LocalVolumePool
		want    int64
		catches string
	}{
		{
			name:    "one bounded pool",
			pools:   []*v1alpha1.LocalVolumePool{testPool("a", "/a", withMax(50))},
			want:    50,
			catches: "an implementation that reports 0 unconditionally",
		},
		{
			name: "two bounded pools sum",
			pools: []*v1alpha1.LocalVolumePool{
				testPool("a", "/a", withMax(50)),
				testPool("b", "/b", withMax(30)),
			},
			want: 80,
			catches: "an implementation taking the MINIMUM, which would report 30 and " +
				"deny pool a the ceiling its admin configured; also one taking the " +
				"maximum, which would report 50. The two counts differ from each " +
				"other and from the sum, so no two rules agree here",
		},
		{
			name: "an unbounded pool makes the node unbounded",
			pools: []*v1alpha1.LocalVolumePool{
				testPool("a", "/a", withMax(50)),
				testPool("b", "/b"),
			},
			want: 0,
			catches: "an implementation that skips zero-valued pools and returns 50; a " +
				"ceiling derived from pools that have none is not a ceiling",
		},
		{
			name:    "a node hosting no pools is unbounded",
			pools:   nil,
			want:    0,
			catches: "an implementation that sums an empty slice to 0 by accident rather than by rule — same answer, and it is worth stating that the empty case is deliberate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{testNode("worker-01", nil)}
			for _, p := range tc.pools {
				objects = append(objects, p)
			}

			n := newTestNode(t, "worker-01", newFakeMounter(), objects...)
			got, err := n.NodeGetInfo(context.Background(), &csispec.NodeGetInfoRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if got.GetMaxVolumesPerNode() != tc.want {
				t.Fatalf("max_volumes_per_node = %d, want %d\ncatches: %s",
					got.GetMaxVolumesPerNode(), tc.want, tc.catches)
			}
		})
	}
}

// A node that cannot resolve its identity must fail registration rather
// than register and then fail every mount.
func TestNodeGetInfoRefusesWhenIdentityIsUnresolved(t *testing.T) {
	const key = "topology.example.com/machine"

	pool := testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.NodeIdentityKey = key
	})
	// The node carries no value for the pool's key. The node NAME is
	// deliberately not used as a fallback: a custom key exists precisely
	// because node names are not stable.
	node := testNode("worker-01", nil)

	n := newTestNode(t, "worker-01", newFakeMounter(), pool, node)

	_, err := n.NodeGetInfo(context.Background(), &csispec.NodeGetInfoRequest{})
	if err == nil {
		t.Fatal("NodeGetInfo succeeded on a node with no value for its pool's nodeIdentityKey")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
}
