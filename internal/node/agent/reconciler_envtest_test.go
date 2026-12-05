// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// envReconciler wires a reconciler over the real apiserver.
func envReconciler(t *testing.T, fs PoolFilesystem, nodeName string) *NodeReconciler {
	t.Helper()
	return &NodeReconciler{
		Client:       envClient,
		APIReader:    envClient,
		Scheme:       envScheme,
		FS:           fs,
		NodeName:     nodeName,
		ResyncPeriod: 60 * time.Second,
	}
}

func createNode(t *testing.T, name string, labels map[string]string) *corev1.Node {
	t.Helper()
	node := testNode(name, labels)
	node.UID = "" // the apiserver assigns it
	if err := envClient.Create(envtestCtx, node); err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, node) })
	return node
}

func createPool(t *testing.T, pool v1alpha1.LocalVolumePool) {
	t.Helper()
	// Callers that care which IDs get allocated set their own range; the
	// rest get a default, since the CRD requires a non-zero one.
	if pool.Spec.ProjectIDRange == (v1alpha1.ProjectIDRange{}) {
		pool.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 70000, End: 99999}
	}
	if err := envClient.Create(envtestCtx, &pool); err != nil {
		t.Fatalf("create pool %s: %v", pool.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &pool) })
}

// The status the reconciler writes must survive a real apiserver — CRD
// schema, status subresource and all. A fake client validates none of it.
func TestEnvtestReconcileWritesAcceptedStatus(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-worker-1", map[string]string{"kubernetes.io/hostname": "env-worker-1"})
	createPool(t, testPool("env-pool-1", map[string]string{"kubernetes.io/hostname": "env-worker-1"}, ""))

	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/env-pool-1": {facts: *facts512GiB()},
	}}
	r := envReconciler(t, fs, "env-worker-1")

	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-1"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &lvn) })

	if lvn.Status.NodeID != "env-worker-1" {
		t.Errorf("nodeID = %q, want env-worker-1", lvn.Status.NodeID)
	}
	if lvn.Status.CapacityBytes != 512<<30 {
		t.Errorf("capacityBytes = %d, want %d", lvn.Status.CapacityBytes, int64(512<<30))
	}
	if len(lvn.Status.Pools) != 1 || lvn.Status.Pools[0].EffectiveInodeLimitPerGiB != 262144 {
		t.Errorf("pools = %+v, want one with effectiveInodeLimitPerGiB 262144", lvn.Status.Pools)
	}
	if cond := meta.FindStatusCondition(lvn.Status.Conditions, ConditionReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition = %+v, want True", cond)
	}
	if len(lvn.Status.PoolRoots) != 1 || lvn.Status.PoolRoots[0].Path != "/opt/env-pool-1" {
		t.Errorf("poolRoots = %+v, want /opt/env-pool-1 recorded", lvn.Status.PoolRoots)
	}

	owners := lvn.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "Node" || owners[0].UID == "" {
		t.Errorf("ownerReferences = %+v, want one Node reference with a real UID", owners)
	}
}

// The derived-ratio branch, end to end through a real apiserver's schema.
// facts512GiB() alone cannot distinguish a real derivation from the derived
// branch being stubbed out to the ceiling constant, because its derived
// value and the ceiling coincide exactly (262144 both ways) — see
// capacity_test.go's facts1536GiB().
func TestEnvtestReconcilePublishesDerivedInodeRatio(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-worker-large", map[string]string{"kubernetes.io/hostname": "env-worker-large"})
	createPool(t, testPool("env-pool-large", map[string]string{"kubernetes.io/hostname": "env-worker-large"}, ""))

	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/env-pool-large": {facts: *facts1536GiB()},
	}}
	r := envReconciler(t, fs, "env-worker-large")

	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-large"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &lvn) })

	if len(lvn.Status.Pools) != 1 || lvn.Status.Pools[0].EffectiveInodeLimitPerGiB != 52428 {
		t.Errorf("pools = %+v, want one with effectiveInodeLimitPerGiB 52428 (the derived value, not the 262144 ceiling)", lvn.Status.Pools)
	}
}

// The duplicate scan must see peer nodes through the API server.
func TestEnvtestDetectsDuplicateIdentityAcrossNodes(t *testing.T) {
	requireEnvtest(t)

	const key = "example.com/stable-id"
	createNode(t, "env-dup-a", map[string]string{key: "shared-identity"})
	createNode(t, "env-dup-b", map[string]string{key: "shared-identity"})

	pool := testPool("env-pool-dup", map[string]string{key: "shared-identity"}, key)
	createPool(t, pool)

	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/env-pool-dup": {facts: *facts512GiB()},
	}}
	r := envReconciler(t, fs, "env-dup-a")

	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-dup-a"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &lvn) })

	cond := meta.FindStatusCondition(lvn.Status.Conditions, ConditionReady)
	if cond == nil {
		t.Fatal("no Ready condition")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonDuplicateNodeIdentity {
		t.Errorf("Ready = %s/%s, want False/DuplicateNodeIdentity — "+
			"an omitted or broken peer scan would leave this True",
			cond.Status, cond.Reason)
	}
}

// A second reconcile must not churn the object.
func TestEnvtestRepeatedReconcileIsStable(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-worker-2", map[string]string{"kubernetes.io/hostname": "env-worker-2"})
	createPool(t, testPool("env-pool-2", map[string]string{"kubernetes.io/hostname": "env-worker-2"}, ""))

	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/env-pool-2": {facts: *facts512GiB()},
	}}
	r := envReconciler(t, fs, "env-worker-2")

	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	var first v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-2"}, &first); err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &first) })

	// Backdate both timestamps. metav1.Time serialises at whole-second
	// precision, so a sub-second sleep cannot distinguish "rewritten" from
	// "untouched" — an hour can, with no timing dependency at all.
	historical := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	first.Status.ObservedAt = historical
	for i := range first.Status.Conditions {
		if first.Status.Conditions[i].Type == ConditionReady {
			first.Status.Conditions[i].LastTransitionTime = historical
		}
	}
	if err := envClient.Status().Update(envtestCtx, &first); err != nil {
		t.Fatalf("backdating status: %v", err)
	}

	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	var second v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-2"}, &second); err != nil {
		t.Fatalf("get: %v", err)
	}

	// The condition did not change, so its transition time must survive.
	got := meta.FindStatusCondition(second.Status.Conditions, ConditionReady)
	if got == nil {
		t.Fatal("no Ready condition after the second reconcile")
	}
	if !got.LastTransitionTime.Equal(&historical) {
		t.Errorf("lastTransitionTime = %v, want the backdated %v — an unchanged condition must keep its transition time",
			got.LastTransitionTime, historical)
	}

	// observedAt is the freshness heartbeat and must be rewritten every pass.
	if second.Status.ObservedAt.Equal(&historical) {
		t.Error("observedAt is still the backdated value; a status with a frozen timestamp cannot be judged stale")
	}
}

// TestEnvtestVolumeChangeRefreshesCapacityWithoutWaitingForResync proves
// the LocalVolume watch actually fires.
func TestEnvtestVolumeChangeRefreshesCapacityWithoutWaitingForResync(t *testing.T) {
	requireEnvtest(t)

	const (
		nodeName = "env-watch-worker"
		poolName = "env-watch-pool"
	)

	// Registered before every other cleanup below (including the manager
	// shutdown), so t.Cleanup's LIFO order runs this LAST -- strictly
	// after mgr.Start has returned. Deleting it any earlier, while the
	// manager is still running, would race a reconcile that could
	// recreate it (e.g.
	t.Cleanup(func() {
		_ = envClient.Delete(envtestCtx, &v1alpha1.LocalVolumeNode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		})
	})

	createNode(t, nodeName, map[string]string{"kubernetes.io/hostname": nodeName})
	createPool(t, testPool(poolName,
		map[string]string{"kubernetes.io/hostname": nodeName}, ""))

	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/" + poolName: {facts: *facts512GiB()},
	}}

	// SkipNameValidation: controller-runtime tracks registered controller
	// names in a process-global set, to catch two controllers in one
	// production process reporting the same metric. Under `go test
	// -count=N`, N>1 reruns this test function in that same process, and
	// each run creates and fully tears down its own manager -- so without
	// this, the second run's SetupWithManager fails with "controller with
	// name localvolumenode already exists" even though nothing is
	// actually double-registered against a live manager.
	skipNameValidation := true
	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:         envScheme,
		LeaderElection: false,
		// "0" disables the listener. Envtest cases run concurrently with
		// the rest of the package and a fixed port would collide.
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}

	r := &NodeReconciler{
		Client:       mgr.GetClient(),
		APIReader:    mgr.GetAPIReader(),
		Scheme:       mgr.GetScheme(),
		FS:           fs,
		NodeName:     nodeName,
		ResyncPeriod: 10 * time.Minute,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}

	ctx, cancel := context.WithCancel(envtestCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mgr.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	// The first publication, driven by the initial Node and Pool events.
	waitForPoolStatus(t, nodeName, poolName, "the first publication",
		func(pool v1alpha1.PoolStatus) bool { return pool.AllocatableBytes > 0 })

	volume := volumeOn("env-watch-volume", nodeName, poolName, 10<<30)
	if err := envClient.Create(envtestCtx, volume); err != nil {
		t.Fatalf("creating volume: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), volume) })

	waitForPoolStatus(t, nodeName, poolName,
		"allocatedBytes to reflect the new volume without waiting for a resync",
		func(pool v1alpha1.PoolStatus) bool { return pool.AllocatedBytes == 10<<30 })
}

// waitForPoolStatus polls the published LocalVolumeNode for up to 15s.
func waitForPoolStatus(
	t *testing.T, nodeName, poolName, what string, match func(v1alpha1.PoolStatus) bool,
) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var lvn v1alpha1.LocalVolumeNode
		if err := envClient.Get(envtestCtx,
			client.ObjectKey{Name: nodeName}, &lvn); err == nil {
			for _, pool := range lvn.Status.Pools {
				if pool.Name == poolName && match(pool) {
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after 15s waiting for %s on pool %q. With ResyncPeriod "+
		"at 10 minutes, the LocalVolume watch is the only thing that could "+
		"have delivered it", what, poolName)
}

// TestEnvtestCapacityCriticalIsWrittenAndBothExtrasSurviveASecondPass is
// the CapacityCritical condition against a real apiserver: publish() carries
// conditions forward and sets each extra
// by type, so a THIRD type must survive a second reconcile with its
// lastTransitionTime intact -- the wrong implementation being a publish
// that rebuilds from empty, or a SetStatusCondition on the wrong slice.
func TestEnvtestCapacityCriticalIsWrittenAndBothExtrasSurviveASecondPass(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-worker-cc", map[string]string{"kubernetes.io/hostname": "env-worker-cc"})
	pool := testPool("env-pool-cc", map[string]string{"kubernetes.io/hostname": "env-worker-cc"}, "")
	pool.Spec.Exhaustion = &v1alpha1.ExhaustionPolicy{HighWaterPercent: 95, LowWaterPercent: 85, MinTaintDurationSeconds: 300}
	createPool(t, pool)

	full := *facts512GiB()
	full.AvailBytes = 20 << 30 // 96.09% used on blocks
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/env-pool-cc": {facts: full}}}
	r := envReconciler(t, fs, "env-worker-cc")
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var lvn v1alpha1.LocalVolumeNode
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-cc"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, &lvn) })

	cc := meta.FindStatusCondition(lvn.Status.Conditions, ConditionCapacityCritical)
	if cc == nil || cc.Status != metav1.ConditionTrue || cc.Reason != ReasonAboveHighWater {
		t.Fatalf("CapacityCritical = %+v, want True/AboveHighWater at 96%%", cc)
	}
	inode := meta.FindStatusCondition(lvn.Status.Conditions, ConditionInodeCapacityOversubscribed)
	if inode == nil {
		t.Fatalf("the inode condition vanished when the second extra was added")
	}
	firstTransition := cc.LastTransitionTime

	time.Sleep(1100 * time.Millisecond) // metav1.Time is whole-second; a re-stamp would move it
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-cc"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	cc = meta.FindStatusCondition(lvn.Status.Conditions, ConditionCapacityCritical)
	if cc == nil || !cc.LastTransitionTime.Equal(&firstTransition) {
		t.Errorf("CapacityCritical after a second pass = %+v, want lastTransitionTime %v preserved", cc, firstTransition)
	}
	if n := len(lvn.Status.Conditions); n != 3 {
		t.Errorf("%d conditions, want exactly 3 (Ready, InodeCapacityOversubscribed, CapacityCritical): %+v", n, lvn.Status.Conditions)
	}

	// And it clears when the filesystem drains.
	drained := *facts512GiB()
	fs.results["/opt/env-pool-cc"] = fakeResult{facts: drained}
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{}); err != nil {
		t.Fatalf("third Reconcile: %v", err)
	}
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: "env-worker-cc"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if cc = meta.FindStatusCondition(lvn.Status.Conditions, ConditionCapacityCritical); cc == nil || cc.Status != metav1.ConditionFalse {
		t.Errorf("CapacityCritical after draining = %+v, want False", cc)
	}
}
