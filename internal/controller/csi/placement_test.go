// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"strings"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func preferred(segments map[string]string) *csispec.TopologyRequirement {
	return &csispec.TopologyRequirement{
		Preferred: []*csispec.Topology{{Segments: segments}},
	}
}

func TestResolvePlacement(t *testing.T) {
	ctx := context.Background()

	t.Run("resolves the preferred segment to its node", func(t *testing.T) {
		c := newTestController(t,
			testPool("default", "/opt/local-volume"),
			testNode("worker-01", nil),
			testNodeStatus("worker-01", "worker-01", "default", 1<<40),
		)

		got, err := c.resolvePlacement(ctx, "default",
			preferred(map[string]string{"kubernetes.io/hostname": "worker-01"}), 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		if got.NodeID != "worker-01" || got.Node.Name != "worker-01" || got.Pool.Name != "default" {
			t.Fatalf("placement = %+v", got)
		}
	})

	// The heart of node identity. The node OBJECT is worker-07; its identity
	// VALUE is rack3-slot2.
	t.Run("a custom identity key resolves by label, not by name", func(t *testing.T) {
		pool := testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
			p.Spec.NodeIdentityKey = "topology.example.com/slot"
		})
		node := testNode("worker-07", map[string]string{"topology.example.com/slot": "rack3-slot2"})

		c := newTestController(t, pool, node,
			testNodeStatus("worker-07", "rack3-slot2", "default", 1<<40))

		got, err := c.resolvePlacement(ctx, "default",
			preferred(map[string]string{"topology.example.com/slot": "rack3-slot2"}), 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		if got.NodeID != "rack3-slot2" {
			t.Fatalf("NodeID = %q, want the label VALUE rack3-slot2", got.NodeID)
		}
		if got.Node.Name != "worker-07" {
			t.Fatalf("Node.Name = %q, want the OBJECT name worker-07", got.Node.Name)
		}
		if got.IdentityKey != "topology.example.com/slot" {
			t.Fatalf("IdentityKey = %q, want the pool's key", got.IdentityKey)
		}
	})

	t.Run("a StorageClass naming a missing pool is InvalidArgument", func(t *testing.T) {
		c := newTestController(t, testNode("worker-01", nil))
		_, err := c.resolvePlacement(ctx, "nope",
			preferred(map[string]string{"kubernetes.io/hostname": "worker-01"}), 1<<30)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
		}
	})

	// Reachable in production: NodeGetInfo publishes one topology segment
	// per NODE, not per pool, so a node hosting only some other pool
	// satisfies the segment and cannot serve this StorageClass. Another
	// node can, so route around.
	t.Run("a node that does not host the pool is ResourceExhausted", func(t *testing.T) {
		pool := testPool("fast", "/opt/fast", func(p *v1alpha1.LocalVolumePool) {
			p.Spec.NodeSelector = map[string]string{"tier": "fast"}
		})
		c := newTestController(t, pool, testNode("worker-01", map[string]string{"tier": "slow"}))

		_, err := c.resolvePlacement(ctx, "fast",
			preferred(map[string]string{"kubernetes.io/hostname": "worker-01"}), 1<<30)
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("code = %v, want ResourceExhausted", status.Code(err))
		}
	})

	t.Run("an identity no node carries is ResourceExhausted", func(t *testing.T) {
		c := newTestController(t, testPool("default", "/opt/local-volume"))
		_, err := c.resolvePlacement(ctx, "default",
			preferred(map[string]string{"kubernetes.io/hostname": "worker-gone"}), 1<<30)
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("code = %v, want ResourceExhausted", status.Code(err))
		}
	})

	// A split brain: two nodes claiming one identity would provision the
	// same volume against two different disks. An operator must fix it,
	// so shout rather than route around.
	t.Run("a duplicate identity is FailedPrecondition", func(t *testing.T) {
		c := newTestController(t,
			testPool("default", "/opt/local-volume"),
			testNode("worker-01", map[string]string{"kubernetes.io/hostname": "shared"}),
			testNode("worker-02", map[string]string{"kubernetes.io/hostname": "shared"}),
		)

		_, err := c.resolvePlacement(ctx, "default",
			preferred(map[string]string{"kubernetes.io/hostname": "shared"}), 1<<30)
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("code = %v, want FailedPrecondition", status.Code(err))
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, "worker-01") || !strings.Contains(msg, "worker-02") {
			t.Fatalf("message %q does not name both nodes; an operator cannot fix what they cannot find", msg)
		}
	})

	// A segment carrying some other key is a broken request.
	// Distinguishing it from "no topology at all" matters, because the
	// second is a legal CSI request and this is not.
	t.Run("a segment missing the pool's identity key is InvalidArgument", func(t *testing.T) {
		c := newTestController(t, testPool("default", "/opt/local-volume"), testNode("worker-01", nil))
		_, err := c.resolvePlacement(ctx, "default",
			preferred(map[string]string{"topology.kubernetes.io/zone": "eu-central-1a"}), 1<<30)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("code = %v, want InvalidArgument", status.Code(err))
		}
	})

	// A CO may send only Requisite, and treating that as "no preference"
	// would place the volume somewhere it did not ask for.
	t.Run("requisite is honoured when preferred is empty", func(t *testing.T) {
		c := newTestController(t,
			testPool("default", "/opt/local-volume"),
			testNode("worker-01", nil), testNodeStatus("worker-01", "worker-01", "default", 10<<30),
			testNode("worker-02", nil), testNodeStatus("worker-02", "worker-02", "default", 90<<30),
		)

		got, err := c.resolvePlacement(ctx, "default", &csispec.TopologyRequirement{
			Requisite: []*csispec.Topology{{Segments: map[string]string{"kubernetes.io/hostname": "worker-01"}}},
		}, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		if got.NodeID != "worker-01" {
			t.Fatalf("NodeID = %q, want worker-01 (the node Requisite named); worker-02 is "+
				"what an implementation that ignored Requisite would choose, since it has "+
				"more allocatable capacity", got.NodeID)
		}
	})
}

// Unreachable through Kubernetes, where WaitForFirstConsumer
// is mandatory and external-provisioner always supplies
// preferred -- but csi-sanity never sets the field, and the CSI spec
// permits the plugin to choose.
func TestResolvePlacementChoosesWhenNoTopologyIsGiven(t *testing.T) {
	// The three nodes have distinct allocatable figures, so "picks the
	// largest", "picks the first" and "picks the last" are three
	// different answers and only one of them is worker-02.
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil), testNodeStatus("worker-01", "worker-01", "default", 10<<30),
		testNode("worker-02", nil), testNodeStatus("worker-02", "worker-02", "default", 90<<30),
		testNode("worker-03", nil), testNodeStatus("worker-03", "worker-03", "default", 50<<30),
	)

	got, err := c.resolvePlacement(context.Background(), "default", nil, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeID != "worker-02" {
		t.Fatalf("chose %q, want worker-02 (the most allocatable)", got.NodeID)
	}
}

// The chosen node must be one that would be ADMITTED, not merely one
// that exists: worker-01 is broken and worker-02 is small but healthy.
// An implementation that ranks by allocatable without calling admit
// picks worker-01, whose status still advertises 90 GiB.
func TestResolvePlacementSkipsNodesAdmitWouldRefuse(t *testing.T) {
	broken := testNodeStatus("worker-01", "worker-01", "default", 90<<30,
		func(n *v1alpha1.LocalVolumeNode) {
			n.Status.Conditions[0].Status = metav1.ConditionFalse
			n.Status.Conditions[0].Reason = "QuotaAccountingDisabled"
		})

	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil), broken,
		testNode("worker-02", nil), testNodeStatus("worker-02", "worker-02", "default", 10<<30),
	)

	got, err := c.resolvePlacement(context.Background(), "default", nil, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if got.NodeID != "worker-02" {
		t.Fatalf("chose %q, want worker-02; worker-01 is NotReady and must not be chosen "+
			"however much capacity its stale status advertises", got.NodeID)
	}
}

func TestResolvePlacementReportsExhaustionWhenNothingFits(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil), testNodeStatus("worker-01", "worker-01", "default", 1<<20),
	)

	_, err := c.resolvePlacement(context.Background(), "default", nil, 1<<30)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("code = %v, want ResourceExhausted", status.Code(err))
	}
}

// Topology() is what external-provisioner writes into
// PV.spec.nodeAffinity, which is the entire mechanism pinning the pod to
// the node holding its data. A wrong key here does not fail
// loudly; it produces a PV that every node satisfies.
func TestPlacementTopologyUsesTheIdentityKeyAndValue(t *testing.T) {
	p := &Placement{IdentityKey: "topology.example.com/slot", NodeID: "rack3-slot2"}

	got := p.Topology()
	if got.GetSegments()["topology.example.com/slot"] != "rack3-slot2" {
		t.Fatalf("segments = %v, want {topology.example.com/slot: rack3-slot2}", got.GetSegments())
	}
	if len(got.GetSegments()) != 1 {
		t.Fatalf("segments = %v, want exactly one", got.GetSegments())
	}
}
