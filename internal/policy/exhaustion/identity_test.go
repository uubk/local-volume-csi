// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

// testNodeName is NOT exhaustiontest.TestNodeID: an implementation that
// reads the Node's NAME or hard-codes kubernetes.io/hostname must fail
// this table rather than pass by coincidence, so the two differ on
// purpose. Needed only here, so it stays local rather than joining the
// shared fixtures.
const testNodeName = "node-worker-07"

func TestVolumesOn(t *testing.T) {
	poolA := exhaustiontest.TestPool("a", nil)
	poolB := exhaustiontest.TestPool("b", nil)
	poolB.Spec.NodeIdentityKey = "" // the default key
	pools := []v1alpha1.LocalVolumePool{*poolA, *poolB}

	node := exhaustiontest.NodeCarrying(testNodeName, exhaustiontest.TestNodeID)
	node.Labels["kubernetes.io/hostname"] = "hostname-07"

	a1 := exhaustiontest.ReadyVolume("a1", "a", 1, 0) // on this node via rack-slot
	a2 := exhaustiontest.ReadyVolume("a2", "a", 1, 0)
	a2.Spec.NodeID = "worker-08" // another node
	b1 := exhaustiontest.ReadyVolume("b1", "b", 1, 0)
	b1.Spec.NodeID = "hostname-07" // on this node via hostname
	b2 := exhaustiontest.ReadyVolume("b2", "b", 1, 0)
	b2.Spec.NodeID = exhaustiontest.TestNodeID        // rack-slot value under the WRONG pool
	c1 := exhaustiontest.ReadyVolume("c1", "c", 1, 0) // a pool that does not exist
	volumes := []v1alpha1.LocalVolume{*a1, *a2, *b1, *b2, *c1}

	got := VolumesOn(node, pools, volumes)
	if names(got["a"]) != "a1" {
		t.Errorf("pool a: %q, want a1 (catches: matching on the Node NAME, or ignoring the pool's key)", names(got["a"]))
	}
	if names(got["b"]) != "b1" {
		t.Errorf("pool b: %q, want b1 (catches: comparing a volume's nodeID against a value under a DIFFERENT pool's key -- b2)", names(got["b"]))
	}
	if _, ok := got["c"]; ok {
		t.Errorf("pool c does not exist and must not appear")
	}

	// A node with the key absent carries nothing under that pool.
	bare := &corev1.Node{}
	bare.Name = "bare"
	if got := VolumesOn(bare, pools, volumes); len(got) != 0 {
		t.Errorf("a Node with no identity labels resolves %v, want nothing (catches: an empty label value matching an empty nodeID)", got)
	}
}

func names(vs []*v1alpha1.LocalVolume) string {
	out := ""
	for _, v := range vs {
		if out != "" {
			out += ","
		}
		out += v.Name
	}
	return out
}

func TestNodesCarrying(t *testing.T) {
	nodes := []corev1.Node{
		*exhaustiontest.NodeCarrying("n1", "v"), *exhaustiontest.NodeCarrying("n2", "v"),
		*exhaustiontest.NodeCarrying("n3", "w"), *exhaustiontest.NodeCarrying("n4", ""),
	}
	if got := NodesCarrying(nodes, exhaustiontest.TestIdentityKey, "v"); len(got) != 2 || got[0] != "n1" || got[1] != "n2" {
		t.Errorf("NodesCarrying(v) = %v, want [n1 n2]", got)
	}
	if got := NodesCarrying(nodes, exhaustiontest.TestIdentityKey, ""); len(got) != 0 {
		t.Errorf("NodesCarrying(\"\") = %v, want nothing: an empty identity matches no node, not the one with the key absent", got)
	}
}
