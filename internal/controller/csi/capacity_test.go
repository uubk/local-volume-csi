// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func TestGetCapacityForOneTopologySegment(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil), testNodeStatus("worker-01", "worker-01", "default", 40<<30),
		testNode("worker-02", nil), testNodeStatus("worker-02", "worker-02", "default", 90<<30),
	)

	resp, err := c.GetCapacity(context.Background(), &csispec.GetCapacityRequest{
		Parameters:         map[string]string{ParamPool: "default"},
		AccessibleTopology: &csispec.Topology{Segments: map[string]string{"kubernetes.io/hostname": "worker-01"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// worker-02 has more. An implementation that summed every node, or
	// that read pools[0] of whichever node it found first, returns
	// something other than 40Gi.
	if resp.GetAvailableCapacity() != 40<<30 {
		t.Fatalf("available = %d, want worker-01's 40Gi", resp.GetAvailableCapacity())
	}
	// Reported assuming overcommitPercent 100, at which the
	// reservation equals the request.
	if resp.GetMaximumVolumeSize().GetValue() != 40<<30 {
		t.Fatalf("maximum_volume_size = %d, want 40Gi", resp.GetMaximumVolumeSize().GetValue())
	}
}

// An unusable pool reports zero capacity, so the scheduler
// creates no volumes there. Reporting anything else would keep steering
// work at a node that cannot serve it.
func TestGetCapacityIsZeroForANodeThatCannotServe(t *testing.T) {
	ctx := context.Background()
	segment := &csispec.Topology{Segments: map[string]string{"kubernetes.io/hostname": "worker-01"}}

	cases := []struct {
		name    string
		status  *v1alpha1.LocalVolumeNode
		catches string
	}{
		{
			name:    "no LocalVolumeNode at all",
			status:  nil,
			catches: "an implementation that errors instead of reporting zero; external-provisioner polls this and an error would be retried forever rather than steering placement",
		},
		{
			name: "the node is NotReady",
			status: testNodeStatus("worker-01", "worker-01", "default", 90<<30,
				func(n *v1alpha1.LocalVolumeNode) {
					n.Status.Conditions[0].Status = metav1.ConditionFalse
					n.Status.Conditions[0].Reason = "NotXFS"
				}),
			catches: "an implementation that reads allocatableBytes without checking readiness. The node still advertises 90Gi from its last good publication, so this is the case where reading the number alone is most tempting and most wrong",
		},
		{
			name:    "the node does not report this pool",
			status:  testNodeStatus("worker-01", "worker-01", "other", 90<<30),
			catches: "an implementation reading pools[0], which would report another pool's capacity for this StorageClass",
		},
		{
			name: "the node's status has gone stale",
			status: testNodeStatus("worker-01", "worker-01", "default", 90<<30,
				func(n *v1alpha1.LocalVolumeNode) {
					n.Status.ObservedAt = metav1.NewTime(testNow.Add(-10 * time.Minute))
				}),
			catches: "an implementation that checks readiness but not age. The fixture leaves Ready:True and 90Gi in place, so ONLY the age can produce zero -- and a dead agent's node keeps both forever, because the LocalVolumeNode's ownerReference is on the Node object rather than on the agent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{testPool("default", "/opt/local-volume"), testNode("worker-01", nil)}
			if tc.status != nil {
				objects = append(objects, tc.status)
			}
			c := newTestController(t, objects...)

			resp, err := c.GetCapacity(ctx, &csispec.GetCapacityRequest{
				Parameters:         map[string]string{ParamPool: "default"},
				AccessibleTopology: segment,
			})
			if err != nil {
				t.Fatalf("GetCapacity must report zero, not error: %v\ncatches: %s", err, tc.catches)
			}
			if resp.GetAvailableCapacity() != 0 {
				t.Fatalf("available = %d, want 0\ncatches: %s", resp.GetAvailableCapacity(), tc.catches)
			}
		})
	}
}

// Verified item 9: csi-sanity sends an entirely empty request.
func TestGetCapacityWithNoParametersOrTopology(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil), testNodeStatus("worker-01", "worker-01", "default", 40<<30),
		testNode("worker-02", nil), testNodeStatus("worker-02", "worker-02", "default", 90<<30),
	)

	resp, err := c.GetCapacity(context.Background(), &csispec.GetCapacityRequest{})
	if err != nil {
		t.Fatalf("an empty GetCapacityRequest must be answered, not rejected: %v", err)
	}
	if resp.GetAvailableCapacity() != 130<<30 {
		t.Fatalf("available = %d, want the sum across nodes (130Gi)", resp.GetAvailableCapacity())
	}
	// A volume cannot span nodes, so the largest volume that could
	// actually be created is bounded by the biggest single node -- not by
	// the cluster-wide sum, which would advertise a size nothing can
	// serve.
	if resp.GetMaximumVolumeSize().GetValue() != 90<<30 {
		t.Fatalf("maximum_volume_size = %d, want the largest single node (90Gi); a volume "+
			"cannot span nodes", resp.GetMaximumVolumeSize().GetValue())
	}
}

// TestGetCapacityDeduplicatesPoolsSharingAFilesystem pins WHICH dedup rule
// the no-pool path uses, not merely that it dedupes at all.
func TestGetCapacityDeduplicatesPoolsSharingAFilesystem(t *testing.T) {
	const (
		defaultAllocatable = 60 << 30
		archiveAllocatable = 20 << 30
		filesystemAvail    = 70 << 30
		want               = filesystemAvail
	)

	shared := testNodeStatus("worker-01", "worker-01", "default", defaultAllocatable,
		func(n *v1alpha1.LocalVolumeNode) {
			n.Status.Pools[0].FilesystemAvailBytes = filesystemAvail
			n.Status.Pools = append(n.Status.Pools, v1alpha1.PoolStatus{
				Name:                 "archive",
				Path:                 "/opt/local-volume/archive",
				FilesystemID:         "0x801",
				TotalBytes:           1 << 40,
				FilesystemAvailBytes: filesystemAvail,
				AllocatableBytes:     archiveAllocatable,
			})
		})

	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testPool("archive", "/opt/local-volume/archive"),
		testNode("worker-01", nil), shared,
	)

	resp, err := c.GetCapacity(context.Background(), &csispec.GetCapacityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetAvailableCapacity(); got != want {
		t.Fatalf("available = %d, want %d.\n"+
			"  %d would mean first-pool-wins, the rule this path used before "+
			"capacity reporting, and one agent.Rollup does not implement.\n"+
			"  %d would mean no deduplication at all: two pools on filesystem "+
			"0x801 describe the same disk, and summing them advertises space "+
			"that does not exist.",
			got, want, defaultAllocatable, defaultAllocatable+archiveAllocatable)
	}
}
