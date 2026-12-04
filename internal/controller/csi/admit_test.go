// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// The controller must not link the node agent's filesystem and
// quota seams, so it restates the Ready condition type rather than
// importing internal/node/agent. This is a TEST import, which costs the
// binary nothing, and it is what stops the two drifting.
func TestConditionReadyMatchesTheAgent(t *testing.T) {
	if conditionReady != agent.ConditionReady {
		t.Fatalf("conditionReady = %q, agent.ConditionReady = %q; a controller and an "+
			"agent that disagree here can no longer find each other's Ready condition at all",
			conditionReady, agent.ConditionReady)
	}
}

// creation is the admission CreateVolume asks for.
func creation(node *corev1.Node, reservationBytes int64) admission {
	return admission{node: node, poolName: "default", reservationBytes: reservationBytes,
		creating: "pvc-new", shortfallCode: codes.ResourceExhausted}
}

func asObjects(volumes []v1alpha1.LocalVolume) []client.Object {
	objects := make([]client.Object, 0, len(volumes))
	for i := range volumes {
		objects = append(objects, &volumes[i])
	}
	return objects
}

func TestAdmit(t *testing.T) {
	ctx := context.Background()
	node := testNode("worker-01", nil)

	// Every case seeds a LocalVolumeNode with 100 GiB allocatable unless
	// it says otherwise, and asks for 1 GiB. That gap is deliberate: a
	// rejection in these cases can only come from the fault the case
	// introduces, never from the arithmetic.
	const plenty = 100 << 30
	const asking = 1 << 30

	cases := []struct {
		name     string
		status   *v1alpha1.LocalVolumeNode
		asking   int64
		wantCode codes.Code
		catches  string
	}{
		{
			name:     "a healthy node with room is admitted",
			status:   testNodeStatus("worker-01", "worker-01", "default", plenty),
			asking:   asking,
			wantCode: codes.OK,
		},
		{
			name:     "an absent LocalVolumeNode reschedules",
			status:   nil,
			asking:   asking,
			wantCode: codes.ResourceExhausted,
			catches:  "an implementation that treats a missing status as 'capacity unknown, proceed anyway', which is rejected by name: a node that cannot report capacity is a node we should not be placing volumes on",
		},
		{
			name: "a stale LocalVolumeNode reschedules",
			status: testNodeStatus("worker-01", "worker-01", "default", plenty,
				func(n *v1alpha1.LocalVolumeNode) {
					// Backdated by construction rather than by sleeping.
					// metav1.Time round-trips at whole-second precision,
					// so a sleep-based version of this test would have to
					// sleep for minutes to observe anything.
					n.Status.ObservedAt = metav1.NewTime(testNow.Add(-10 * time.Minute))
				}),
			asking:   asking,
			wantCode: codes.ResourceExhausted,
			catches:  "an implementation with no staleness check at all. Note the node still reports 100 GiB free and Ready:True, so the ONLY thing that can reject it is the age -- a check that looked at capacity or conditions would admit it",
		},
		{
			name: "a node whose Ready condition is False shouts",
			status: testNodeStatus("worker-01", "worker-01", "default", plenty,
				func(n *v1alpha1.LocalVolumeNode) {
					n.Status.Conditions[0].Status = metav1.ConditionFalse
					n.Status.Conditions[0].Reason = "QuotaEnforcementDisabled"
					n.Status.Conditions[0].Message = "run: xfs_quota -x -c 'enable -p' /opt/local-volume"
				}),
			asking:   asking,
			wantCode: codes.FailedPrecondition,
			catches:  "an implementation that returns ResourceExhausted for every fault. This one is FailedPrecondition BY NAME, because ResourceExhausted 'would trigger a silent reschedule and mask the cause' -- and the cause here is a one-line fix an admin will never be told about",
		},
		{
			name: "a node with no Ready condition at all shouts",
			status: testNodeStatus("worker-01", "worker-01", "default", plenty,
				func(n *v1alpha1.LocalVolumeNode) { n.Status.Conditions = nil }),
			asking:   asking,
			wantCode: codes.FailedPrecondition,
			catches:  "an implementation that only rejects an explicit False, and so treats an agent that has not yet written a condition as healthy",
		},
		{
			name:     "a node not reporting this pool reschedules",
			status:   testNodeStatus("worker-01", "worker-01", "other-pool", plenty),
			asking:   asking,
			wantCode: codes.ResourceExhausted,
			catches:  "an implementation that reads status.pools[0] rather than finding the pool by name, which would admit against a DIFFERENT pool's capacity",
		},
		{
			name:     "a reservation larger than allocatable reschedules",
			status:   testNodeStatus("worker-01", "worker-01", "default", 1<<30),
			asking:   2 << 30,
			wantCode: codes.ResourceExhausted,
			catches:  "no check at all; this is the recovery path for stale capacity data, and it must not be skipped",
		},
		{
			name:     "a reservation exactly equal to allocatable is admitted",
			status:   testNodeStatus("worker-01", "worker-01", "default", 2<<30),
			asking:   2 << 30,
			wantCode: codes.OK,
			catches:  "an off-by-one using > instead of >=, which rejects a volume that exactly fits -- invisible at every other size",
		},
		{
			name:     "an unusable pool reporting zero capacity reschedules",
			status:   testNodeStatus("worker-01", "worker-01", "default", 0),
			asking:   asking,
			wantCode: codes.ResourceExhausted,
			catches:  "nothing on its own, but an unusable pool reports zero capacity, and this pins that zero behaves like zero rather than like 'unset, so unlimited'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{node}
			if tc.status != nil {
				objects = append(objects, tc.status)
			}
			c := newTestController(t, objects...)

			err := c.admit(ctx, creation(node, tc.asking))
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("admit = %v (code %v), want %v\ncatches: %s", err, got, tc.wantCode, tc.catches)
			}
		})
	}
}

// TestAdmitAgreesWithWhatTheAgentPublishes is the seam between the two
// halves of capacity accounting.
func TestAdmitAgreesWithWhatTheAgentPublishes(t *testing.T) {
	const (
		poolLimit  = 100 << 30
		reserved   = 10 << 30
		fsAvail    = 400 << 30 // never the binding constraint
		volumeSize = 10 << 30
	)

	pool := testPool("default", "/opt/local-volume",
		func(p *v1alpha1.LocalVolumePool) {
			p.Spec.CapacityBytes = poolLimit
			p.Spec.ReservedBytes = reserved
		})

	// 100Gi limit - 10Gi reserved = 90Gi of budget, so nine 10Gi volumes
	// fit exactly and the tenth must not.
	for booked := 0; booked <= 9; booked++ {
		t.Run(fmt.Sprintf("%d_volumes_booked", booked), func(t *testing.T) {
			volumes := make([]v1alpha1.LocalVolume, 0, booked)
			for i := 0; i < booked; i++ {
				volumes = append(volumes, *testVolume(fmt.Sprintf("v%d", i), volumeSize))
			}

			// The agent's half, driven for real.
			poolStatus := agent.PoolStatusFor(*pool, &agent.PoolFacts{
				FilesystemID: 0x801,
				TotalBytes:   512 << 30,
				AvailBytes:   fsAvail,
				TotalInodes:  268_435_456,
				MaxInodes:    268_435_456,
				FreeInodes:   200_000_000,
			}, volumes)
			rolled := agent.Rollup([]v1alpha1.PoolStatus{poolStatus})
			rolled.NodeID = "worker-01"
			rolled.ObservedAt = metav1.NewTime(testNow)
			rolled.Pools = []v1alpha1.PoolStatus{poolStatus}
			rolled.Conditions = []metav1.Condition{{
				Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready",
				LastTransitionTime: metav1.NewTime(testNow),
			}}

			published := &v1alpha1.LocalVolumeNode{
				ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
				Status:     rolled,
			}

			// The controller's half, driven for real.
			c := newTestController(t, append(asObjects(volumes),
				pool, testNode("worker-01", nil), published)...)
			err := c.admit(context.Background(), creation(testNode("worker-01", nil),
				v1alpha1.ReservationFor(volumeSize, 100)))

			wantAdmitted := booked < 9
			if wantAdmitted && err != nil {
				t.Fatalf("with %d volumes booked (%d Gi of a %d Gi budget), admit "+
					"refused a %d Gi reservation: %v\n"+
					"  The agent published allocatableBytes = %d. If that number is "+
					"the FILESYSTEM's 400Gi rather than the pool's remaining budget, "+
					"the aggregation is not reaching the field admit reads.",
					booked, booked*volumeSize>>30, (poolLimit-reserved)>>30,
					volumeSize>>30, err, poolStatus.AllocatableBytes)
			}
			if !wantAdmitted {
				if err == nil {
					t.Fatalf("with 9 volumes booked the budget is exhausted, but admit "+
						"accepted a tenth. allocatableBytes = %d, want 0",
						poolStatus.AllocatableBytes)
				}
				if status.Code(err) != codes.ResourceExhausted {
					t.Fatalf("code = %s, want ResourceExhausted: another node could "+
						"serve this volume, so it must reschedule rather than fail "+
						"the workload", status.Code(err))
				}
			}
		})
	}
}

// TestAdmitSeesOvercommitTheSameWayTheAgentDoes pins the seam under the
// one transformation that could plausibly be applied on one side only.
func TestAdmitSeesOvercommitTheSameWayTheAgentDoes(t *testing.T) {
	const (
		poolLimit  = 100 << 30
		reserved   = 10 << 30
		volumeSize = 40 << 30
		overcommit = 400
	)

	pool := testPool("default", "/opt/local-volume",
		func(p *v1alpha1.LocalVolumePool) {
			p.Spec.CapacityBytes = poolLimit
			p.Spec.ReservedBytes = reserved
			p.Spec.MaxOvercommitPercent = overcommit
		})

	// Nine 40Gi volumes at 400% book 9 x 10Gi = 90Gi, exactly the budget.
	volumes := make([]v1alpha1.LocalVolume, 0, 9)
	for i := 0; i < 9; i++ {
		volumes = append(volumes, *testVolume(fmt.Sprintf("v%d", i), volumeSize,
			func(v *v1alpha1.LocalVolume) { v.Spec.OvercommitPercent = overcommit }))
	}

	poolStatus := agent.PoolStatusFor(*pool, &agent.PoolFacts{
		FilesystemID: 0x801,
		TotalBytes:   512 << 30,
		AvailBytes:   400 << 30,
		TotalInodes:  268_435_456,
		MaxInodes:    268_435_456,
		FreeInodes:   200_000_000,
	}, volumes)

	if poolStatus.AllocatedBytes != 90<<30 {
		t.Fatalf("allocatedBytes = %d, want %d.\n"+
			"  %d means the agent summed spec.requestedBytes rather than the "+
			"reservation. bhard is requestedBytes ALWAYS, while "+
			"reservationBytes is requestedBytes x 100 / overcommitPercent, and "+
			"pool accounting is the sum of reservations -- conflating the two "+
			"is called out as a bug in the spec itself.",
			poolStatus.AllocatedBytes, int64(90<<30), int64(360<<30))
	}
	if poolStatus.AllocatableBytes != 0 {
		t.Fatalf("allocatableBytes = %d, want 0: 90Gi booked against a 90Gi "+
			"budget leaves nothing", poolStatus.AllocatableBytes)
	}

	rolled := agent.Rollup([]v1alpha1.PoolStatus{poolStatus})
	rolled.NodeID = "worker-01"
	rolled.ObservedAt = metav1.NewTime(testNow)
	rolled.Pools = []v1alpha1.PoolStatus{poolStatus}
	rolled.Conditions = []metav1.Condition{{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready",
		LastTransitionTime: metav1.NewTime(testNow),
	}}
	published := &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-01"},
		Status:     rolled,
	}

	c := newTestController(t, append(asObjects(volumes),
		pool, testNode("worker-01", nil), published)...)

	// A tenth volume of the same shape books another 10Gi and must not fit.
	err := c.admit(context.Background(), creation(testNode("worker-01", nil),
		v1alpha1.ReservationFor(volumeSize, overcommit)))
	if err == nil {
		t.Fatal("a tenth 40Gi volume at 400% was admitted into an exhausted " +
			"90Gi budget")
	}
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("code = %s, want ResourceExhausted", status.Code(err))
	}
}

// The message is the whole value of a ResourceExhausted here: an operator
// looking at a Pending PVC needs the two numbers, not a category.
func TestAdmitNamesTheNumbersWhenItRefuses(t *testing.T) {
	node := testNode("worker-01", nil)
	c := newTestController(t, node, testNodeStatus("worker-01", "worker-01", "default", 1<<30))

	err := c.admit(context.Background(), creation(node, 5<<30))
	msg := status.Convert(err).Message()
	for _, want := range []string{"worker-01", "default"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q does not mention %q", msg, want)
		}
	}
	if !strings.Contains(msg, "5368709120") && !strings.Contains(msg, "5") {
		t.Fatalf("message %q carries neither the requested size nor the available one", msg)
	}
}

// allocatableFor is the ranking key for the node choice, so a
// fault must sort last rather than sorting first as a huge number.
func TestAllocatableForIsZeroWhenTheNodeCannotServe(t *testing.T) {
	node := testNode("worker-01", nil)

	t.Run("absent status", func(t *testing.T) {
		c := newTestController(t, node)
		if got := c.allocatableFor(context.Background(), node, "default"); got != 0 {
			t.Fatalf("allocatableFor = %d, want 0", got)
		}
	})

	t.Run("healthy status", func(t *testing.T) {
		c := newTestController(t, node, testNodeStatus("worker-01", "worker-01", "default", 42<<30))
		if got := c.allocatableFor(context.Background(), node, "default"); got != 42<<30 {
			t.Fatalf("allocatableFor = %d, want %d", got, int64(42<<30))
		}
	})

	// A NotReady node keeps advertising whatever capacity its last good
	// publication reported, so reading AllocatableBytes
	// directly would sort the BROKEN node to the top of the
	// ranking. 90 GiB is deliberately nonzero: a naive implementation
	// that only zeroes out an absent status or an absent pool would
	// still return this number and pass.
	t.Run("NotReady status", func(t *testing.T) {
		c := newTestController(t, node, testNodeStatus("worker-01", "worker-01", "default", 90<<30,
			func(n *v1alpha1.LocalVolumeNode) {
				n.Status.Conditions[0].Status = metav1.ConditionFalse
				n.Status.Conditions[0].Reason = "QuotaEnforcementDisabled"
			}))
		if got := c.allocatableFor(context.Background(), node, "default"); got != 0 {
			t.Fatalf("allocatableFor = %d, want 0", got)
		}
	})

	t.Run("stale status", func(t *testing.T) {
		c := newTestController(t, node, testNodeStatus("worker-01", "worker-01", "default", 90<<30,
			func(n *v1alpha1.LocalVolumeNode) {
				n.Status.ObservedAt = metav1.NewTime(testNow.Add(-10 * time.Minute))
			}))
		if got := c.allocatableFor(context.Background(), node, "default"); got != 0 {
			t.Fatalf("allocatableFor = %d, want 0", got)
		}
	})
}

// The published figure says 10 GiB are free whatever exists, so only the bookings the
// API server holds can make these differ.
func TestAdmitCountsTheBookingsThatExistNow(t *testing.T) {
	on := func(nodeID, poolName string) func(*v1alpha1.LocalVolume) {
		return func(v *v1alpha1.LocalVolume) { v.Spec.NodeID, v.Spec.PoolName = nodeID, poolName }
	}
	cases := []struct {
		name   string
		volume *v1alpha1.LocalVolume
		want   codes.Code
	}{
		{"a booking the agent has not published", testVolume("pvc-a", 8<<30), codes.ResourceExhausted},
		{"one on another node", testVolume("pvc-a", 8<<30, on("worker-02", "default")), codes.OK},
		{"one in another pool", testVolume("pvc-a", 8<<30, on("worker-01", "archive")), codes.OK},
		{"one that overcommits books less", testVolume("pvc-a", 8<<30,
			func(v *v1alpha1.LocalVolume) { v.Spec.OvercommitPercent = 400 }), codes.OK},
		{"the volume being created itself", testVolume("pvc-new", 8<<30), codes.OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := testNode("worker-01", nil)
			c := newTestController(t, node, tc.volume, testNodeStatus("worker-01", "worker-01", "default", 10<<30,
				func(n *v1alpha1.LocalVolumeNode) { n.Status.Pools[0].PoolLimitBytes = 10 << 30 }))
			if err := c.admit(context.Background(), creation(node, 8<<30)); status.Code(err) != tc.want {
				t.Fatalf("admit = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReserveGivesUpWhenTheCallerDoes(t *testing.T) {
	node := testNode("worker-01", nil)
	c := newTestController(t, node, testNodeStatus("worker-01", "worker-01", "default", 10<<30))
	release, err := c.reserve(context.Background(), creation(node, 1<<30))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.reserve(ctx, creation(node, 1<<30)); status.Code(err) != codes.Aborted {
		t.Fatalf("reserve on a locked node = %v, want Aborted", err)
	}

	release()
	release, err = c.reserve(context.Background(), creation(node, 1<<30))
	if err != nil {
		t.Fatalf("reserve after release = %v", err)
	}
	release()
}
