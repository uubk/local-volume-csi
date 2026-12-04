// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
)

// envController seeds a real apiserver and returns a Controller reading
// and writing it. The node-agent stand-in's stop function is registered
// via t.Cleanup here, not returned: a caller writing
// `c, stop:= envController(...); defer stop()` would run that defer
// before its own later-registered t.Cleanup(s), stopping the driver
// before a cleanup that deletes a volume runs -- leaving nothing to
// clear the node-cleanup finalizer the driver itself added, so the
// object enters Terminating and never leaves etcd for the rest of the
// test binary's life.
func envController(
	t *testing.T, prefix string, mutatePool ...func(*v1alpha1.LocalVolumePool),
) *Controller {
	t.Helper()
	requireEnvtest(t)

	poolName := prefix + "-pool"
	nodeName := prefix + "-worker"

	pool := testPool(poolName, "/opt/local-volume")
	for _, m := range mutatePool {
		m(pool)
	}
	if err := envClient.Create(envtestCtx, pool); err != nil {
		t.Fatalf("creating pool %q: %v", poolName, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), pool) })

	node := testNode(nodeName, nil)
	if err := envClient.Create(envtestCtx, node); err != nil {
		t.Fatalf("creating node %q: %v", nodeName, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), node) })

	// testNodeStatus builds the whole object including Status, but a
	// plain Create against a real apiserver does NOT persist status --
	// the apiserver honours the status subresource unconditionally,
	// unlike the fake client, which only does because
	// WithStatusSubresource was passed. So the object is
	// created bare and its status is written through a follow-up
	// Status().Update(), which is the single most likely way to lose an
	// hour here: skip it, and the seeded node has no capacity, and every
	// admission fails with a confusing ResourceExhausted.
	seeded := testNodeStatus(nodeName, nodeName, poolName, 1<<40)
	nodeStatus := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	if err := envClient.Create(envtestCtx, nodeStatus); err != nil {
		t.Fatalf("creating LocalVolumeNode %q: %v", nodeName, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), nodeStatus) })
	nodeStatus.Status = seeded.Status
	if err := envClient.Status().Update(envtestCtx, nodeStatus); err != nil {
		t.Fatalf("writing status for LocalVolumeNode %q: %v", nodeName, err)
	}

	c := &Controller{
		Client:    envClient,
		APIReader: envClient,
		// Short enough that a convergence wait finishes quickly, long
		// enough not to hammer a real apiserver.
		PollInterval:     10 * time.Millisecond,
		ProvisionTimeout: 10 * time.Second,
		// testNodeStatus anchors ObservedAt to the fixed fixture time
		// testNow, not the wall clock -- matching newTestController's
		// convention, and for the same reason: admit() compares
		// c.now().Sub(observed.Status.ObservedAt.Time), and if Now
		// defaulted to the real time.Now() here, staleness would depend
		// on how far the real clock has drifted from testNow since the
		// fixture was written, which produced exactly this: a bogus
		// several-hour-stale ResourceExhausted the first time this ran.
		Now:              func() time.Time { return testNow },
		NodeStatusMaxAge: time.Hour,
	}

	stop := startEnvDriver(t, nodeName, nodeName)
	t.Cleanup(stop)
	return c
}

// startEnvDriver runs the node-agent stand-in as a goroutine restricted
// to one node's volumes, and returns a func that stops it.
func startEnvDriver(t *testing.T, nodeName, nodeID string) func() {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				driveEnvVolumes(envtestCtx, nodeName, nodeID)
			}
		}
	}()

	return func() {
		cancel()
		<-done
		// One more pass, synchronous, after the goroutine has fully
		// exited. LIFO cleanup ordering makes a test's own
		// volume-delete cleanup run before this stop func, so by now
		// any Delete it issued has already been round-tripped through
		// the apiserver and the deletion timestamp is set -- but the
		// ticker goroutine above runs on a 5ms cadence, and cancel()
		// does not wait for one more tick to fire: if the goroutine was
		// parked on the select with no tick pending when ctx.Done()
		// closed, it exits without ever seeing that deletion timestamp,
		// and nothing is left to clear the node-cleanup finalizer.
		driveEnvVolumes(envtestCtx, nodeName, nodeID)
	}
}

// driveEnvVolumes is create_test.go's driveVolumes, restricted to one
// node's volumes, plus the node half republishEnvNodeStatus adds below --
// this is the whole node-agent stand-in now, not just the volume side.
func driveEnvVolumes(ctx context.Context, nodeName, nodeID string) {
	var volumes v1alpha1.LocalVolumeList
	if err := envClient.List(ctx, &volumes); err != nil {
		return
	}
	for i := range volumes.Items {
		volume := &volumes.Items[i]
		if volume.Spec.NodeID != nodeID {
			continue
		}

		if volume.DeletionTimestamp != nil {
			if len(volume.Finalizers) > 0 {
				volume.Finalizers = nil
				_ = envClient.Update(ctx, volume)
			}
			continue
		}
		if len(volume.Finalizers) == 0 {
			volume.Finalizers = []string{"localvolume.k8s.maxf.dev/node-cleanup"}
			if err := envClient.Update(ctx, volume); err != nil {
				continue
			}
		}
		// Failed is terminal, so the stand-in must not walk a
		// volume back out of it. See the function comment above.
		if volume.Status.Phase == v1alpha1.VolumePhaseFailed {
			continue
		}
		if volume.Status.Phase != v1alpha1.VolumePhaseReady {
			volume.Status.Phase = v1alpha1.VolumePhaseReady
			volume.Status.ProjectID = 70000
			volume.Status.AppliedQuotaBytes = volume.Spec.RequestedBytes
			_ = envClient.Status().Update(ctx, volume)
		}
	}

	// The node half of the agent's work. Kept in this function rather
	// than a fourth stand-in copy: three copies were already recorded of
	// this driver and the risk that a fix to one never reaches the
	// others, so the answer to "these need node status too" is to extend
	// the one they would have been copied from.
	republishEnvNodeStatus(ctx, nodeName, nodeID)
}

// envPoolFacts is the filesystem every envtest pool sits on: 1 TiB, all
// of it free.
var envPoolFacts = &agent.PoolFacts{
	FilesystemID: 0x801,
	TotalBytes:   1 << 40,
	AvailBytes:   1 << 40,
	TotalInodes:  268_435_456,
	MaxInodes:    268_435_456,
	FreeInodes:   268_000_000,
}

// republishEnvNodeStatus recomputes one node's LocalVolumeNode the way
// NodeReconciler would, from the live LocalVolume list.
func republishEnvNodeStatus(ctx context.Context, nodeName, nodeID string) {
	var published v1alpha1.LocalVolumeNode
	if err := envClient.Get(ctx, client.ObjectKey{Name: nodeName}, &published); err != nil {
		return
	}

	var volumes v1alpha1.LocalVolumeList
	if err := envClient.List(ctx, &volumes); err != nil {
		return
	}
	mine := make([]v1alpha1.LocalVolume, 0, len(volumes.Items))
	for _, volume := range volumes.Items {
		if volume.Spec.NodeID == nodeID {
			mine = append(mine, volume)
		}
	}

	statuses := make([]v1alpha1.PoolStatus, 0, len(published.Status.Pools))
	for _, existing := range published.Status.Pools {
		var pool v1alpha1.LocalVolumePool
		if err := envClient.Get(ctx, client.ObjectKey{Name: existing.Name}, &pool); err != nil {
			statuses = append(statuses, existing)
			continue
		}
		statuses = append(statuses, agent.PoolStatusFor(pool, envPoolFacts, mine))
	}

	rolled := agent.Rollup(statuses)
	rolled.NodeID = published.Status.NodeID
	// testNow, not the wall clock: admit() compares against ObservedAt and
	// the whole package anchors to the fixed fixture time. Using
	// metav1.Now() here reintroduces the several-hour-stale
	// ResourceExhausted envController's comment describes.
	rolled.ObservedAt = metav1.NewTime(testNow)
	rolled.Pools = statuses
	rolled.Conditions = published.Status.Conditions
	published.Status = rolled
	_ = envClient.Status().Update(ctx, &published)
}

// waitForAllocated blocks until one pool's published allocatedBytes
// reaches want, or fails the test.
func waitForAllocated(t *testing.T, nodeName, poolName string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last int64
	for time.Now().Before(deadline) {
		var published v1alpha1.LocalVolumeNode
		if err := envClient.Get(envtestCtx,
			client.ObjectKey{Name: nodeName}, &published); err == nil {
			for _, pool := range published.Status.Pools {
				if pool.Name != poolName {
					continue
				}
				last = pool.AllocatedBytes
				if last == want {
					return
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("pool %q on %q reported allocatedBytes = %d after 5s, want %d",
		poolName, nodeName, last, want)
}

// envCreateRequest builds a CreateVolumeRequest pinned to one pool and one
// node by prefix: a plain createRequest, then Parameters[ParamPool] and
// AccessibilityRequirements overridden to match. prefix must match what
// was passed to envController, whose own poolName/nodeName follow the
// same "prefix-pool"/"prefix-worker" convention.
func envCreateRequest(name string, bytes int64, prefix string) *csispec.CreateVolumeRequest {
	return createRequest(name, bytes, func(r *csispec.CreateVolumeRequest) {
		r.Parameters[ParamPool] = prefix + "-pool"
		r.AccessibilityRequirements = preferred(map[string]string{"kubernetes.io/hostname": prefix + "-worker"})
	})
}

func envDeleteRequest(id string) *csispec.DeleteVolumeRequest {
	return &csispec.DeleteVolumeRequest{VolumeId: id}
}

// The status subresource is the trap: a plain Create does not persist
// status, so a LocalVolumeNode seeded without a follow-up
// Status().Update() has no capacity and every admission fails with a
// confusing ResourceExhausted. Asserting it here means the harness itself
// is verified rather than assumed.
func TestEnvtestSeedPersistsNodeStatus(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "seed")

	var node v1alpha1.LocalVolumeNode
	if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "seed-worker"}, &node); err != nil {
		t.Fatal(err)
	}
	if len(node.Status.Pools) == 0 {
		t.Fatal("the seeded LocalVolumeNode has no status.pools; a plain Create does not " +
			"persist status, and every admission would fail with a confusing ResourceExhausted")
	}
}

// The apiserver applies the CRD's +kubebuilder:default markers, which the
// fake client does not. This pins that what CreateVolume writes survives
// a real round trip -- including the fields it sets explicitly, which
// must not be silently replaced by a default.
func TestCreateVolumeAgainstARealAPIServer(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "create")

	resp, err := c.CreateVolume(envtestCtx, envCreateRequest("pvc-envtest-create", 8<<30, "create"))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetVolume().GetVolumeId() != "pvc-envtest-create" {
		t.Fatalf("volume id = %q", resp.GetVolume().GetVolumeId())
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-create"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.OvercommitPercent != 100 {
		t.Fatalf("spec.overcommitPercent = %d, want 100", volume.Spec.OvercommitPercent)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeEnforce {
		t.Fatalf("spec.quotaMode = %q", volume.Spec.QuotaMode)
	}
	if volume.Spec.Provenance != v1alpha1.ProvenanceNative {
		t.Fatalf("spec.provenance = %q", volume.Spec.Provenance)
	}
	t.Cleanup(func() { _ = c.Client.Delete(envtestCtx, &volume) })
}

// NodeID, poolName and path are immutable by CEL.
// ControllerExpandVolume patches the whole object with Update, so a
// version that rebuilt the spec, or that recomputed the path from a
// re-resolved pool, would be REJECTED by the apiserver here and accepted
// silently by the fake client.
func TestControllerExpandVolumeDoesNotPerturbImmutableFields(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "expand")

	if _, err := c.CreateVolume(envtestCtx, envCreateRequest("pvc-envtest-expand", 4<<30, "expand")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var v v1alpha1.LocalVolume
		if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-expand"}, &v); err == nil {
			_ = c.Client.Delete(envtestCtx, &v)
		}
	})

	if _, err := c.ControllerExpandVolume(envtestCtx,
		expandRequest("pvc-envtest-expand", 8<<30)); err != nil {
		t.Fatalf("expanding through a real apiserver: %v", err)
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-expand"}, &volume); err != nil {
		t.Fatal(err)
	}
	if volume.Spec.RequestedBytes != 8<<30 {
		t.Fatalf("spec.requestedBytes = %d, want 8Gi", volume.Spec.RequestedBytes)
	}
}

// The finalizer protocol against a real apiserver, which enforces
// finalizer semantics itself rather than emulating them.
func TestDeleteVolumeAgainstARealAPIServer(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "delete")

	if _, err := c.CreateVolume(envtestCtx, envCreateRequest("pvc-envtest-delete", 1<<30, "delete")); err != nil {
		t.Fatal(err)
	}

	if _, err := c.DeleteVolume(envtestCtx, envDeleteRequest("pvc-envtest-delete")); err != nil {
		t.Fatal(err)
	}

	var volume v1alpha1.LocalVolume
	if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-delete"}, &volume); err == nil {
		t.Fatalf("the volume still exists after DeleteVolume returned success: %+v", volume.ObjectMeta)
	}
}

// Verified item 6, from the other side. csi-sanity's names are rejected
// by a real apiserver, and CreateVolume must report that as
// InvalidArgument rather than Internal -- an Internal would be retried
// forever by external-provisioner instead of surfacing on the PVC.
func TestCreateVolumeMapsAnInvalidNameToInvalidArgument(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "badname")

	// Uppercase: exactly what sanity.PseudoUUID produces, and not a legal
	// DNS-1123 subdomain.
	req := createRequest("pvc-INVALID-NAME", 1<<30)
	req.Parameters[ParamPool] = "badname-pool"
	req.AccessibilityRequirements = preferred(map[string]string{"kubernetes.io/hostname": "badname-worker"})

	_, err := c.CreateVolume(envtestCtx, req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument; an Internal here would be retried "+
			"forever instead of surfacing on the PVC (err: %v)", status.Code(err), err)
	}
}

// CEL validation the fake client enforces none of: spec.path must be
// absolute, requestedBytes has Minimum=1, overcommitPercent has
// Minimum=100, and ClaimRef.Namespace/Name have MinLength=1. Each of
// these is a hand-built object rather than a CreateVolume call, because
// CreateVolume itself never emits a bad value -- the point is to pin what
// the apiserver does when something OTHER than CreateVolume (a bad
// migration, a hand-edited manifest) tries to.
func TestLocalVolumeCELValidation(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "cel")

	base := func(mutate func(*v1alpha1.LocalVolume)) *v1alpha1.LocalVolume {
		v := &v1alpha1.LocalVolume{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "pvc-cel-"},
			Spec: v1alpha1.LocalVolumeSpec{
				NodeID:            "cel-worker",
				PoolName:          "cel-pool",
				Path:              "/opt/local-volume/pvc-cel",
				RequestedBytes:    1 << 30,
				OvercommitPercent: 100,
			},
		}
		mutate(v)
		return v
	}

	cases := []struct {
		name string
		v    *v1alpha1.LocalVolume
	}{
		{
			name: "relative path is rejected",
			v:    base(func(v *v1alpha1.LocalVolume) { v.Spec.Path = "relative/path" }),
		},
		{
			name: "requestedBytes below Minimum=1 is rejected",
			v:    base(func(v *v1alpha1.LocalVolume) { v.Spec.RequestedBytes = 0 }),
		},
		{
			name: "overcommitPercent below Minimum=100 is rejected",
			v:    base(func(v *v1alpha1.LocalVolume) { v.Spec.OvercommitPercent = 99 }),
		},
		{
			name: "claim with an empty namespace is rejected",
			v: base(func(v *v1alpha1.LocalVolume) {
				v.Spec.Claim = &v1alpha1.ClaimRef{Namespace: "", Name: "data-postgres-0"}
			}),
		},
		{
			name: "claim with an empty name is rejected",
			v: base(func(v *v1alpha1.LocalVolume) {
				v.Spec.Claim = &v1alpha1.ClaimRef{Namespace: "prod", Name: ""}
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Client.Create(envtestCtx, tc.v)
			if err == nil {
				t.Cleanup(func() { _ = c.Client.Delete(envtestCtx, tc.v) })
				t.Fatalf("the apiserver accepted %+v; the fake client would too, because it "+
					"evaluates neither CEL rules nor OpenAPI minimums", tc.v.Spec)
			}
		})
	}
}

// NodeID, poolName and path are each immutable by their own
// CEL rule ("self == oldSelf"). This exercises the rule directly, on a
// plain Update -- TestControllerExpandVolumeDoesNotPerturbImmutableFields
// above pins that ControllerExpandVolume in particular does not trip it;
// this pins that the apiserver itself would refuse it if something did.
func TestLocalVolumeImmutabilityIsEnforcedByTheAPIServer(t *testing.T) {
	requireEnvtest(t)
	c := envController(t, "immute")

	req := createRequest("pvc-envtest-immute", 1<<30)
	req.Parameters[ParamPool] = "immute-pool"
	req.AccessibilityRequirements = preferred(map[string]string{"kubernetes.io/hostname": "immute-worker"})
	if _, err := c.CreateVolume(envtestCtx, req); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var v v1alpha1.LocalVolume
		if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-immute"}, &v); err == nil {
			_ = c.Client.Delete(envtestCtx, &v)
		}
	})

	cases := []struct {
		name    string
		mutate  func(*v1alpha1.LocalVolume)
		message string
	}{
		{"nodeID", func(v *v1alpha1.LocalVolume) { v.Spec.NodeID = "someone-else" }, "nodeID is immutable"},
		{"poolName", func(v *v1alpha1.LocalVolume) { v.Spec.PoolName = "someone-elses-pool" }, "poolName is immutable"},
		{"path", func(v *v1alpha1.LocalVolume) { v.Spec.Path = "/opt/local-volume/somewhere-else" }, "path is immutable"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var volume v1alpha1.LocalVolume
			if err := c.Client.Get(envtestCtx, client.ObjectKey{Name: "pvc-envtest-immute"}, &volume); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&volume)
			if err := c.Client.Update(envtestCtx, &volume); err == nil {
				t.Fatalf("the apiserver accepted a change to %s; CEL's self == oldSelf rule "+
					"should have rejected it (%s)", tc.name, tc.message)
			}
		})
	}
}

// TestCreateVolumeIsRefusedOnceThePoolBudgetIsBooked is the create-path
// half of what capacity reporting changes.
func TestCreateVolumeIsRefusedOnceThePoolBudgetIsBooked(t *testing.T) {
	const (
		poolBudget = 30 << 30
		volumeSize = 10 << 30
	)
	c := envController(t, "budget", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.CapacityBytes = poolBudget
	})

	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("pvc-budget-%d", i)
		resp, err := c.CreateVolume(envtestCtx, envCreateRequest(name, volumeSize, "budget"))
		if err != nil {
			t.Fatalf("create %d of 3 failed, but %d Gi fits in a %d Gi budget: %v",
				i, int64(volumeSize>>30), int64(poolBudget>>30), err)
		}
		t.Cleanup(func() { _, _ = c.DeleteVolume(context.Background(), envDeleteRequest(name)) })
		if resp.GetVolume().GetCapacityBytes() != volumeSize {
			t.Fatalf("create %d returned %d bytes, want %d",
				i, resp.GetVolume().GetCapacityBytes(), int64(volumeSize))
		}
	}

	// Wait for the stand-in to publish the third reservation before
	// testing the boundary. Without this the test races the 5ms driver
	// ticker: CreateVolume returns once the volume is Ready, which does
	// not imply the node status has been republished, so the fourth
	// create could read a status showing only two volumes and be admitted
	// for a reason that has nothing to do with the code under test.
	waitForAllocated(t, "budget-worker", "budget-pool", 3*volumeSize)

	_, err := c.CreateVolume(envtestCtx, envCreateRequest("pvc-budget-4", volumeSize, "budget"))
	if err == nil {
		t.Fatal("the fourth 10Gi volume was admitted into a 30Gi pool. " +
			"allocatableBytes is still tracking the filesystem's 1 TiB rather " +
			"than the pool budget with booked reservations subtracted")
	}
	if got := status.Code(err); got != codes.ResourceExhausted {
		t.Fatalf("code = %s, want ResourceExhausted: another node could serve "+
			"this volume, so external-provisioner must clear the selected-node "+
			"annotation and reschedule rather than fail the workload "+
			"", got)
	}
	// Reach past the code to the message. FailedPrecondition and
	// ResourceExhausted are both produced by admit for different reasons,
	// and an unusable pool would also land here -- so assert this is the
	// capacity refusal specifically.
	if !strings.Contains(err.Error(), "allocatable") {
		t.Errorf("message %q does not name the allocatable shortfall, so it "+
			"cannot be distinguished from the NotReady or absent-pool "+
			"refusals that share this code", err.Error())
	}
}

// TestRepeatedExpansionCannotOverCommitThePool is the sharper half.
func TestRepeatedExpansionCannotOverCommitThePool(t *testing.T) {
	const poolBudget = 30 << 30
	c := envController(t, "expandbudget", func(p *v1alpha1.LocalVolumePool) {
		p.Spec.CapacityBytes = poolBudget
	})

	const name = "pvc-expandbudget"
	if _, err := c.CreateVolume(envtestCtx,
		envCreateRequest(name, 10<<30, "expandbudget")); err != nil {
		t.Fatalf("initial create: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DeleteVolume(context.Background(), envDeleteRequest(name)) })

	waitForAllocated(t, "expandbudget-worker", "expandbudget-pool", 10<<30)

	// 15, 20, 25, 30 all fit inside the 30Gi budget. Each waits for the
	// republish for the same reason the create loop above does -- and
	// here it is load-bearing rather than merely anti-flake: expansion
	// charges only its DELTA, so if the published allocatedBytes lags, the
	// deltas are all measured against the same stale headroom and the test
	// would pass for exactly the reason it exists to disprove.
	for _, size := range []int64{15 << 30, 20 << 30, 25 << 30, 30 << 30} {
		if _, err := c.ControllerExpandVolume(envtestCtx,
			expandRequest(name, size)); err != nil {
			t.Fatalf("expanding to %d Gi failed, but it fits in a %d Gi budget: %v",
				size>>30, int64(poolBudget>>30), err)
		}
		waitForAllocated(t, "expandbudget-worker", "expandbudget-pool", size)
	}

	_, err := c.ControllerExpandVolume(envtestCtx, expandRequest(name, 35<<30))
	if err == nil {
		t.Fatal("expansion past the pool budget was accepted. This is the " +
			"unbounded-over-commit path: ControllerExpandVolume charges only " +
			"its own delta, which is correct, but only if allocatedBytes " +
			"actually grows as the volume does")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("code = %s, want FailedPrecondition: an expansion is bound to the node "+
			"the volume already lives on, so nothing can reschedule it to another node. A "+
			"capacity shortfall here means an operator must grow the pool, which is "+
			"exactly the case admit.go's own rule assigns to FailedPrecondition rather "+
			"than ResourceExhausted (ResourceExhausted is for 'whenever ANOTHER node "+
			"could serve'; that is not true of an in-place expansion)", got)
	}
	// Reach past the code to the message, as the create test's sibling
	// assertion does. Not load-bearing here the way it is there: the four
	// expansions immediately above already establish, within this test,
	// that the node exists, is Ready, reports this pool and is not stale
	// -- so this refusal cannot be any of the other admitCapacityCode()
	// faults, which keep ResourceExhausted regardless of the caller.
	if !strings.Contains(err.Error(), "allocatable") {
		t.Errorf("message %q does not name the allocatable shortfall", err.Error())
	}

	// The rejected call must not have patched the object.
	var volume v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); err != nil {
		t.Fatalf("get: %v", err)
	}
	if volume.Spec.RequestedBytes != 30<<30 {
		t.Fatalf("spec.requestedBytes = %d, want %d: the refused expansion "+
			"patched the volume anyway, so the pool is over-committed and the "+
			"error is cosmetic", volume.Spec.RequestedBytes, int64(30<<30))
	}
}

// Proves the t.Cleanup(stop) fix in envController, rather than assuming
// it. Before that fix, envController returned a stop func and every case
// above called `defer stop()`, which runs before a test's OWN later
// t.Cleanup callbacks -- so the volume-delete cleanups in
// TestCreateVolumeAgainstARealAPIServer,
// TestControllerExpandVolumeDoesNotPerturbImmutableFields and
// TestLocalVolumeImmutabilityIsEnforcedByTheAPIServer ran with the
// driver already stopped: nothing was left to clear the node-cleanup
// finalizer the driver itself had added, so each Delete call set a
// deletion timestamp and then went nowhere, leaking a permanently
// Terminating LocalVolume for the rest of the test binary's life.
func TestEnvtestCasesLeaveNoVolumesBehind(t *testing.T) {
	requireEnvtest(t)

	var volumes v1alpha1.LocalVolumeList
	if err := envClient.List(envtestCtx, &volumes); err != nil {
		t.Fatal(err)
	}
	for i := range volumes.Items {
		v := &volumes.Items[i]
		t.Errorf("leftover LocalVolume %q (deletionTimestamp=%v, finalizers=%v) from an "+
			"earlier case; if it is Terminating, that case's driver stopped before its "+
			"cleanup could clear the node-cleanup finalizer",
			v.Name, v.DeletionTimestamp, v.Finalizers)
	}
}
