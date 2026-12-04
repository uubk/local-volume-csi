// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// conditionReady is the only condition type LocalVolumeNode carries. Its
// REASON names the fault; there is deliberately no per-fault boolean,
// which would read True on every healthy node forever.
const conditionReady = "Ready"

// admission is one reservation to be booked against a pool on a node.
type admission struct {
	node             *corev1.Node
	poolName         string
	reservationBytes int64

	// creating names the volume a CreateVolume call is about to create. A
	// concurrent call for the same volume may already have created it, and
	// must not be refused because of its own booking. Empty for an expansion,
	// whose reservation is only the increase.
	creating string

	// shortfallCode is returned when the pool lacks the capacity. Every other
	// refusal has a code of its own.
	shortfallCode codes.Code
}

// reserve admits a reservation and, if it fits, keeps the node locked until the caller
// has written it to a LocalVolume and calls release.
//
// The capacity is computed from the bookings the API server holds at that moment. What
// the node agent published last does not include volumes it has not seen yet, and
// CreateVolume calls for one node arrive in parallel.
//
// The lock is per process. external-provisioner and external-resizer elect their
// leaders separately, so a create and an expansion can still run in two replicas at
// once; the live read leaves them only the time between it and the write to collide.
func (c *Controller) reserve(ctx context.Context, a admission) (release func(), err error) {
	unlock, err := c.bookings.lock(ctx, a.node.Name)
	if err != nil {
		return nil, status.Errorf(codes.Aborted,
			"waiting for other volumes being placed on node %q: %v", a.node.Name, err)
	}
	if err := c.admit(ctx, a); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// admit decides whether a reservation fits on its node right now.
func (c *Controller) admit(ctx context.Context, a admission) error {
	observed, pool, err := c.servingPool(ctx, a.node, a.poolName)
	if err != nil {
		return err
	}

	var volumes v1alpha1.LocalVolumeList
	if err := c.APIReader.List(ctx, &volumes); err != nil {
		return status.Errorf(codes.Internal, "listing the volumes booked on node %q: %v", a.node.Name, err)
	}
	var booked int64
	for i := range volumes.Items {
		volume := &volumes.Items[i]
		if volume.Name == a.creating || volume.Spec.PoolName != a.poolName ||
			volume.Spec.NodeID != observed.Status.NodeID {
			continue
		}
		booked += v1alpha1.ReservationFor(volume.Spec.RequestedBytes, volume.Spec.OvercommitPercent)
	}

	// >= rather than >: a volume that exactly fits, fits.
	allocatable := pools.Allocatable(
		pool.PoolLimitBytes, pool.ReservedBytes, booked, pool.FilesystemAvailBytes)
	if allocatable < a.reservationBytes {
		return status.Errorf(a.shortfallCode,
			"pool %q on node %q has %d bytes allocatable, which cannot hold a "+
				"reservation of %d bytes", a.poolName, a.node.Name, allocatable, a.reservationBytes)
	}
	return nil
}

// servingPool returns what a node publishes about itself and one of its pools, or an
// error saying why volumes cannot be placed there.
func (c *Controller) servingPool(
	ctx context.Context, node *corev1.Node, poolName string,
) (*v1alpha1.LocalVolumeNode, *v1alpha1.PoolStatus, error) {
	// Named by the KUBERNETES NODE, not by the identity value: the
	// ownerReference that garbage-collects this object references the
	// Node by name and UID, so the object name follows the Node.
	var observed v1alpha1.LocalVolumeNode
	if err := c.APIReader.Get(ctx, client.ObjectKey{Name: node.Name}, &observed); err != nil {
		if apierrors.IsNotFound(err) {
			// The agent has not started, is not ready, or never ran here.
			// Treating this as "capacity unknown, proceed anyway" would
			// create volumes on nodes that may not be able to serve them.
			return nil, nil, status.Errorf(codes.ResourceExhausted,
				"node %q publishes no LocalVolumeNode; a node that cannot report "+
					"capacity is not a node to place volumes on", node.Name)
		}
		return nil, nil, status.Errorf(codes.Internal, "reading LocalVolumeNode %q: %v", node.Name, err)
	}

	// Stale counts exactly as absent ("absent or
	// stale"). An agent that stopped reporting an hour ago is describing
	// a disk that has moved on without it.
	if age := c.now().Sub(observed.Status.ObservedAt.Time); age > c.nodeStatusMaxAge() {
		return nil, nil, status.Errorf(codes.ResourceExhausted,
			"node %q last reported capacity %s ago (limit %s); it has stopped reporting",
			node.Name, age.Truncate(time.Second), c.nodeStatusMaxAge())
	}

	// One unusable pool makes the whole node NotReady, and the reason
	// names the fault with its remedy. Surfacing that
	// reason here is the difference between an operator running one
	// xfs_quota command and an operator wondering why volumes keep
	// landing elsewhere.
	ready := meta.FindStatusCondition(observed.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		reason, message := "NoReadyCondition", "the node agent has not reported readiness yet"
		if ready != nil {
			reason, message = ready.Reason, ready.Message
		}
		return nil, nil, status.Errorf(codes.FailedPrecondition,
			"node %q is not ready to serve volumes (%s): %s", node.Name, reason, message)
	}

	pool := findPoolStatus(observed.Status.Pools, poolName)
	if pool == nil {
		// The node hosts the pool by selector but has not observed it
		// yet. Transient, and another node can serve now.
		return nil, nil, status.Errorf(codes.ResourceExhausted,
			"node %q reports no status for pool %q yet", node.Name, poolName)
	}
	return &observed, pool, nil
}

// allocatableFor is the capacity a node last published for a pool, or zero if it
// cannot serve. It ranks candidate nodes; only reserve decides.
func (c *Controller) allocatableFor(ctx context.Context, node *corev1.Node, poolName string) int64 {
	_, pool, err := c.servingPool(ctx, node, poolName)
	if err != nil {
		return 0
	}
	return pool.AllocatableBytes
}

// findPoolStatus locates one pool's entry by NAME.
func findPoolStatus(pools []v1alpha1.PoolStatus, name string) *v1alpha1.PoolStatus {
	for i := range pools {
		if pools[i].Name == name {
			return &pools[i]
		}
	}
	return nil
}
