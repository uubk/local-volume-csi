// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"strings"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func expandRequest(id string, bytes int64) *csispec.ControllerExpandVolumeRequest {
	return &csispec.ControllerExpandVolumeRequest{
		VolumeId:      id,
		CapacityRange: &csispec.CapacityRange{RequiredBytes: bytes},
	}
}

func TestControllerExpandVolumeGrowsTheRequest(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-grow", 4<<30)); err != nil {
		t.Fatal(err)
	}

	resp, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-grow", 8<<30))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCapacityBytes() != 8<<30 {
		t.Fatalf("capacity = %d, want %d", resp.GetCapacityBytes(), int64(8<<30))
	}
	// Kubelet must call NodeExpandVolume, which is
	// where the new bhard is confirmed. Returning false here would make
	// kubelet clear FileSystemResizePending immediately and report a
	// resize that has not happened.
	if !resp.GetNodeExpansionRequired() {
		t.Fatal("node_expansion_required = false; kubelet would report the resize complete " +
			"before the node had raised bhard")
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: "pvc-grow"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.RequestedBytes != 8<<30 {
		t.Fatalf("spec.requestedBytes = %d, want %d; the CR is the transport and nothing "+
			"else tells the agent to grow", volume.Spec.RequestedBytes, int64(8<<30))
	}
}

func TestControllerExpandVolumeRejections(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-fixed", 4<<30)); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		req      *csispec.ControllerExpandVolumeRequest
		wantCode codes.Code
		// wantMsg is a substring the error must carry. It exists because
		// the code alone cannot separate two of these rows: a nil
		// capacity_range and a shrink BOTH return InvalidArgument, so an
		// implementation that dropped the explicit nil check and let
		// GetRequiredBytes() return 0 would fall into the shrink branch
		// and produce the same code. Only the message tells them apart.
		wantMsg string
		catches string
	}{
		{
			name:     "no volume id",
			req:      &csispec.ControllerExpandVolumeRequest{CapacityRange: &csispec.CapacityRange{RequiredBytes: 1 << 30}},
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "no capacity range",
			req:      &csispec.ControllerExpandVolumeRequest{VolumeId: "pvc-fixed"},
			wantCode: codes.InvalidArgument,
			wantMsg:  "capacity_range",
			catches: "an implementation that reads GetCapacityRange().GetRequiredBytes() on a nil range, gets 0, and then treats the volume as shrinking. " +
				"The CODE cannot catch that -- the shrink branch also returns InvalidArgument -- so wantMsg is what discriminates: the shrink path says \"cannot shrink\", this one names the field",
		},
		{
			name:     "a volume that does not exist",
			req:      expandRequest("pvc-nope", 8<<30),
			wantCode: codes.NotFound,
		},
		{
			name:     "shrinking",
			req:      expandRequest("pvc-fixed", 1<<30),
			wantCode: codes.InvalidArgument,
			catches:  "an implementation that patches whatever it is given. XFS can never shrink a quota below what is written, and Kubernetes forbids it at the API level anyway",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.ControllerExpandVolume(ctx, tc.req)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("code = %v, want %v (err: %v)\ncatches: %s", got, tc.wantCode, err, tc.catches)
			}
			if tc.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tc.wantMsg) {
				t.Fatalf("message = %q, want it to contain %q\ncatches: %s",
					status.Convert(err).Message(), tc.wantMsg, tc.catches)
			}
		})
	}
}

// external-resizer retries, so an expansion to the size the volume
// already has must succeed rather than being read as a shrink.
func TestControllerExpandVolumeToTheSameSizeIsANoOp(t *testing.T) {
	c, stop := readyCluster(t)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-same-size", 4<<30)); err != nil {
		t.Fatal(err)
	}

	resp, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-same-size", 4<<30))
	if err != nil {
		t.Fatalf("re-expanding to the current size must succeed: %v", err)
	}
	if resp.GetCapacityBytes() != 4<<30 {
		t.Fatalf("capacity = %d, want %d", resp.GetCapacityBytes(), int64(4<<30))
	}
	// The no-op branch is a SECOND return statement, so the growth test's
	// assertion does not cover it: a regression dropping the field to Go's
	// zero value here alone would leave kubelet believing no node-side
	// work is needed, and it would never call NodeExpandVolume at all.
	if !resp.GetNodeExpansionRequired() {
		t.Fatal("node_expansion_required = false on the no-op path")
	}
}

// "Controller re-checks pool capacity for the DELTA."
//
// The node has 5Gi allocatable. The FIRST assertion is what discriminates:
// growing 4Gi -> 8Gi is a 4Gi delta, which fits, while an implementation
// checking the whole 8Gi refuses it. The second (8Gi -> 20Gi, a 12Gi
// delta) is refused under either reading, since 20Gi whole and 12Gi delta
// both exceed 5Gi -- it pins that the check exists at all, not that it
// uses the delta.
func TestControllerExpandVolumeChecksTheDeltaNotTheWhole(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume"),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 5<<30),
	)
	stop := startDriver(t, c)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-delta", 4<<30)); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-delta", 8<<30)); err != nil {
		t.Fatalf("a 4Gi delta must fit in 5Gi allocatable: %v", err)
	}

	// 8Gi -> 20Gi is a 12Gi delta, which does not.
	_, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-delta", 20<<30))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition for a delta larger than allocatable. "+
			"An expansion is bound to the node the volume already lives on -- nothing can "+
			"reschedule it to another node -- so a capacity shortfall here means an operator "+
			"must grow the pool, not that another node could serve it. admit.go's own rule "+
			"(ResourceExhausted 'whenever ANOTHER node could serve', FailedPrecondition "+
			"'when an operator must act') makes ResourceExhausted the wrong code on this path",
			status.Code(err))
	}
}

// The delta is a RESERVATION delta, so overcommit divides it exactly as
// it divides an initial reservation. At 400%, growing
// 4Gi -> 20Gi is a 16Gi request delta but only a 4Gi reservation delta,
// which fits in 5Gi.
func TestControllerExpandVolumeAppliesOvercommitToTheDelta(t *testing.T) {
	c := newTestController(t,
		testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
			p.Spec.MaxOvercommitPercent = 400
		}),
		testNode("worker-01", nil),
		testNodeStatus("worker-01", "worker-01", "default", 5<<30),
	)
	stop := startDriver(t, c)
	defer stop()
	ctx := context.Background()

	if _, err := c.CreateVolume(ctx, createRequest("pvc-thin-grow", 4<<30,
		func(r *csispec.CreateVolumeRequest) { r.Parameters[ParamOvercommitPercent] = "400" })); err != nil {
		t.Fatal(err)
	}

	if _, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-thin-grow", 20<<30)); err != nil {
		t.Fatalf("a 16Gi request delta at 400%% books 4Gi and must fit in 5Gi: %v", err)
	}
}

// identityKeyForVolume re-reads the pool to find the key nodeCarrying
// must List on, separately from the key placement resolved when the
// volume was created. A pool using the DEFAULT key gives that re-read
// nothing to get wrong: a bug that silently substituted the default key
// would produce the same value, and this suite would not notice.
func TestControllerExpandVolumeResolvesTheVolumesPoolIdentityKey(t *testing.T) {
	pool := testPool("default", "/opt/local-volume", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.NodeIdentityKey = "topology.example.com/slot"
	})
	node := testNode("worker-07", map[string]string{"topology.example.com/slot": "rack3-slot2"})

	c := newTestController(t, pool, node,
		testNodeStatus("worker-07", "rack3-slot2", "default", 1<<40))
	stop := startDriver(t, c)
	defer stop()
	ctx := context.Background()

	created, err := c.CreateVolume(ctx, createRequest("pvc-custom-key", 4<<30,
		func(r *csispec.CreateVolumeRequest) {
			r.AccessibilityRequirements = preferred(map[string]string{"topology.example.com/slot": "rack3-slot2"})
		}))
	if err != nil {
		t.Fatal(err)
	}

	// A wrong key here "does not fail loudly, it produces a PV that
	// every node satisfies" -- silently destroying the node-affinity
	// guarantee this whole mechanism exists for. The node side pins
	// Placement.Topology() in isolation; this pins that CreateVolume
	// builds the Placement from the POOL's key rather than a hardcoded
	// kubernetes.io/hostname.
	topo := created.GetVolume().GetAccessibleTopology()
	if len(topo) != 1 || topo[0].GetSegments()["topology.example.com/slot"] != "rack3-slot2" {
		t.Fatalf("accessible_topology = %v, want one segment on topology.example.com/slot "+
			"pinning rack3-slot2", topo)
	}

	if _, err := c.ControllerExpandVolume(ctx, expandRequest("pvc-custom-key", 8<<30)); err != nil {
		t.Fatalf("expansion failed, which means identityKeyForVolume did not resolve the "+
			"pool's custom nodeIdentityKey: %v", err)
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(ctx, client.ObjectKey{Name: "pvc-custom-key"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.RequestedBytes != 8<<30 {
		t.Fatalf("spec.requestedBytes = %d, want %d", volume.Spec.RequestedBytes, int64(8<<30))
	}
}
