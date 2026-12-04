// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
)

func TestNodeAcceptsStatusOnlyObject(t *testing.T) {
	n := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-07"}}
	if err := k8sClient.Create(ctx, n); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, n) })

	n.Status = v1alpha1.LocalVolumeNodeStatus{
		ObservedAt:       metav1.Now(),
		CapacityBytes:    1 << 40,
		AllocatedBytes:   412316860416,
		UsedBytes:        388709171200,
		AllocatableBytes: 533996048384,
		InodesTotal:      524288000,
		InodesAllocated:  812500000,
		VolumeCount:      37,
		PoolCount:        1,
		Pools: []v1alpha1.PoolStatus{{
			Name:         "default",
			Path:         "/opt/local-volume",
			FilesystemID: "0x801",
			TotalBytes:   1 << 40,
		}},
	}
	if err := k8sClient.Status().Update(ctx, n); err != nil {
		t.Fatalf("status update: %v", err)
	}

	var got v1alpha1.LocalVolumeNode
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(n), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.VolumeCount != 37 {
		t.Errorf("volumeCount = %d, want 37", got.Status.VolumeCount)
	}
	if len(got.Status.Pools) != 1 || got.Status.Pools[0].FilesystemID != "0x801" {
		t.Errorf("pool status did not round-trip: %+v", got.Status.Pools)
	}
}

// InodesAllocated is allowed to exceed InodesTotal — that IS oversubscription,
// which the design reports rather than prevents. A validation
// rule forbidding it would make the condition unrepresentable.
func TestNodeAllowsInodeOversubscription(t *testing.T) {
	n := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: "oversubscribed"}}
	if err := k8sClient.Create(ctx, n); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, n) })

	n.Status.InodesTotal = 100
	n.Status.InodesAllocated = 500
	if err := k8sClient.Status().Update(ctx, n); err != nil {
		t.Fatalf("oversubscription must be representable, not rejected: %v", err)
	}
}

// status.nodeID and pools[].effectiveInodeLimitPerGiB must round-trip.
// Both are values the agent derives; a derived value the apiserver drops
// is a value an operator cannot debug.
func TestLocalVolumeNodeStatusCarriesNodeIDAndEffectiveInodeRatio(t *testing.T) {
	node := &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "inode-ratio-roundtrip"},
	}
	if err := k8sClient.Create(ctx, node); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, node) })

	node.Status.NodeID = "worker-07"
	node.Status.Pools = []v1alpha1.PoolStatus{{
		Name:                      "default",
		Path:                      "/opt/local-volume",
		EffectiveInodeLimitPerGiB: 52428,
	}}
	if err := k8sClient.Status().Update(ctx, node); err != nil {
		t.Fatalf("status update: %v", err)
	}

	var got v1alpha1.LocalVolumeNode
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(node), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.NodeID != "worker-07" {
		t.Errorf("nodeID = %q, want %q", got.Status.NodeID, "worker-07")
	}
	if len(got.Status.Pools) != 1 || got.Status.Pools[0].EffectiveInodeLimitPerGiB != 52428 {
		t.Errorf("pools = %+v, want one pool with effectiveInodeLimitPerGiB 52428", got.Status.Pools)
	}
}
