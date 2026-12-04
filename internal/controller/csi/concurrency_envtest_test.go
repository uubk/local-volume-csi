// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// concurrently runs call n times at once and counts the codes it returns.
func concurrently(n int, call func(i int) error) map[codes.Code]int {
	results := make([]codes.Code, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			results[i] = status.Code(call(i))
		})
	}
	close(start)
	wg.Wait()

	counts := map[codes.Code]int{}
	for _, code := range results {
		counts[code]++
	}
	return counts
}

// bookedOn sums what every volume on a node reserves, from the API server.
func bookedOn(t *testing.T, nodeID string) int64 {
	t.Helper()
	var volumes v1alpha1.LocalVolumeList
	if err := envClient.List(envtestCtx, &volumes); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for i := range volumes.Items {
		if v := &volumes.Items[i]; v.Spec.NodeID == nodeID {
			sum += v1alpha1.ReservationFor(v.Spec.RequestedBytes, v.Spec.OvercommitPercent)
		}
	}
	return sum
}

// external-provisioner sends many CreateVolume calls at once, and the node agent
// publishes a booking only after it has seen it. The requests here all arrive before
// it has published any of them.
func TestConcurrentCreatesCannotOverbookThePool(t *testing.T) {
	const (
		poolBudget = 30 << 30
		volumeSize = 10 << 30
		requests   = 12
	)
	c := envController(t, "parcreate", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.CapacityBytes = poolBudget
	})
	waitForPoolLimit(t, "parcreate-worker", "parcreate-pool", poolBudget)

	counts := concurrently(requests, func(i int) error {
		name := fmt.Sprintf("pvc-parcreate-%d", i)
		t.Cleanup(func() { _, _ = c.DeleteVolume(context.Background(), envDeleteRequest(name)) })
		_, err := c.CreateVolume(envtestCtx, envCreateRequest(name, volumeSize, "parcreate"))
		return err
	})

	if booked := bookedOn(t, "parcreate-worker"); booked != poolBudget {
		t.Errorf("%d GiB booked in a %d GiB pool", booked>>30, int64(poolBudget)>>30)
	}
	if counts[codes.OK] != 3 || counts[codes.ResourceExhausted] != requests-3 {
		t.Errorf("codes = %v, want 3 OK and %d ResourceExhausted", counts, requests-3)
	}
}

func TestConcurrentExpansionsCannotOverbookThePool(t *testing.T) {
	const poolBudget = 30 << 30
	c := envController(t, "parexpand", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.CapacityBytes = poolBudget
	})
	waitForPoolLimit(t, "parexpand-worker", "parexpand-pool", poolBudget)

	const volumes = 3
	name := func(i int) string { return fmt.Sprintf("pvc-parexpand-%d", i) }
	for i := range volumes {
		if _, err := c.CreateVolume(envtestCtx, envCreateRequest(name(i), 5<<30, "parexpand")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = c.DeleteVolume(context.Background(), envDeleteRequest(name(i))) })
	}
	waitForAllocated(t, "parexpand-worker", "parexpand-pool", volumes*5<<30)

	// 15 GiB is left and each wants 10 more. Retried on Aborted, as external-resizer
	// does: the agent stand-in also writes these objects.
	counts := concurrently(volumes, func(i int) error {
		for {
			_, err := c.ControllerExpandVolume(envtestCtx, expandRequest(name(i), 15<<30))
			if status.Code(err) != codes.Aborted {
				return err
			}
		}
	})

	if booked := bookedOn(t, "parexpand-worker"); booked > poolBudget {
		t.Errorf("%d GiB booked in a %d GiB pool", booked>>30, int64(poolBudget)>>30)
	}
	if counts[codes.OK] != 1 || counts[codes.FailedPrecondition] != volumes-1 {
		t.Errorf("codes = %v, want 1 OK and %d FailedPrecondition", counts, volumes-1)
	}
}

// Two calls for the SAME volume must both succeed: a retry refused because of its own
// first attempt's booking would make the scheduler pick another node for a volume that
// already exists on this one.
func TestConcurrentCreatesOfOneVolumeBothSucceed(t *testing.T) {
	const poolBudget = 10 << 30
	c := envController(t, "parsame", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.CapacityBytes = poolBudget
	})
	waitForPoolLimit(t, "parsame-worker", "parsame-pool", poolBudget)

	const name = "pvc-parsame"
	t.Cleanup(func() { _, _ = c.DeleteVolume(context.Background(), envDeleteRequest(name)) })
	counts := concurrently(4, func(int) error {
		_, err := c.CreateVolume(envtestCtx, envCreateRequest(name, poolBudget, "parsame"))
		return err
	})
	if counts[codes.OK] != 4 {
		t.Errorf("codes = %v, want 4 OK", counts)
	}
}

// waitForPoolLimit blocks until the agent stand-in has published the pool's own budget
// in place of the fixture's.
func waitForPoolLimit(t *testing.T, nodeName, poolName string, want int64) {
	t.Helper()
	eventually(t, func() bool {
		var published v1alpha1.LocalVolumeNode
		if err := envClient.Get(envtestCtx, client.ObjectKey{Name: nodeName}, &published); err != nil {
			return false
		}
		pool := findPoolStatus(published.Status.Pools, poolName)
		return pool != nil && pool.PoolLimitBytes == want
	})
}
