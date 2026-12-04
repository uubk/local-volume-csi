// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

// noSchedule is needed only by this package's envtest suite, so it
// stays local rather than joining the shared fixtures.
func noSchedule(high, low, dwellSeconds int32) *v1alpha1.ExhaustionPolicy {
	return &v1alpha1.ExhaustionPolicy{
		OutOfSpacePolicy: v1alpha1.OutOfSpaceNoSchedule,
		HighWaterPercent: high, LowWaterPercent: low, MinTaintDurationSeconds: dwellSeconds,
		VolumeEventThresholdsPercent: []int32{75, 90, 95, 100},
		PoolEventThresholdsPercent:   []int32{75, 90, 95},
	}
}

// poolStatusAt is a PoolStatus for an 8 GiB filesystem at the given
// fullness on blocks, with inodes at 1%.
func poolStatusAt(name string, blocksPercent int64) v1alpha1.PoolStatus {
	const total = 8 << 30
	return v1alpha1.PoolStatus{
		Name: name, Path: exhaustiontest.TestPoolPath, FilesystemID: "0x801",
		TotalBytes: total, FilesystemAvailBytes: total - total*blocksPercent/100,
		InodesTotal: 1_000_000, InodesFree: 990_000,
	}
}

// newReconciler hands the SAME client to both readers, with a fixed clock
// and a FakeRecorder. The events suite
// swaps the recorder for a real one where the event's ADDRESS is the
// claim.
func newReconciler(t *testing.T, now time.Time) (*Reconciler, *record.FakeRecorder) {
	t.Helper()
	recorder := record.NewFakeRecorder(64)
	return &Reconciler{Client: envClient, APIReader: envClient, Recorder: recorder, Now: func() time.Time { return now }}, recorder
}

func reconcileNode(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(envtestCtx, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
		t.Fatalf("reconciling Node %s: %v", name, err)
	}
}

func createEnvNode(t *testing.T, name, identity string, taints ...corev1.Taint) *corev1.Node {
	t.Helper()
	node := exhaustiontest.NodeCarrying(name, identity)
	node.Spec.Taints = taints
	if err := envClient.Create(envtestCtx, node); err != nil {
		t.Fatalf("creating Node %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), node) })
	return node
}

func createEnvPool(t *testing.T, name string, policy *v1alpha1.ExhaustionPolicy) *v1alpha1.LocalVolumePool {
	t.Helper()
	pool := exhaustiontest.TestPool(name, policy)
	if err := envClient.Create(envtestCtx, pool); err != nil {
		t.Fatalf("creating LocalVolumePool %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), pool) })
	return pool
}

// createEnvVolume creates lv and writes its status through the
// subresource (no agent runs here).
func createEnvVolume(t *testing.T, lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	status := lv.Status
	lv.Status = v1alpha1.LocalVolumeStatus{}
	lv.UID = ""
	// The apiserver refuses a Create carrying a resourceVersion, and
	// TestScaleDownAnnotationFollowsVolumesAndRespectsForeignProtection
	// re-creates the SAME lv value after deleting it, so the field the
	// previous status Update stamped has to be cleared here rather than in
	// the caller.
	lv.ResourceVersion = ""
	if err := envClient.Create(envtestCtx, lv); err != nil {
		t.Fatalf("creating LocalVolume %s: %v", lv.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), lv) })
	lv.Status = status
	if err := envClient.Status().Update(envtestCtx, lv); err != nil {
		t.Fatalf("writing LocalVolume %s status: %v", lv.Name, err)
	}
	return lv
}

// publishStatus creates or updates the LocalVolumeNode named for the
// node with the given pool statuses -- what the agent would publish.
func publishStatus(t *testing.T, nodeName, nodeID string, statuses ...v1alpha1.PoolStatus) *v1alpha1.LocalVolumeNode {
	t.Helper()
	lvn := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: nodeName}, lvn); err != nil {
		if err := envClient.Create(envtestCtx, lvn); err != nil {
			t.Fatalf("creating LocalVolumeNode %s: %v", nodeName, err)
		}
		t.Cleanup(func() { _ = envClient.Delete(context.Background(), lvn) })
	}
	lvn.Status = v1alpha1.LocalVolumeNodeStatus{NodeID: nodeID, ObservedAt: metav1.Now(), Pools: statuses, PoolCount: int32(len(statuses))}
	for _, s := range statuses {
		lvn.Status.CapacityBytes += s.TotalBytes
	}
	if err := envClient.Status().Update(envtestCtx, lvn); err != nil {
		t.Fatalf("writing LocalVolumeNode %s status: %v", nodeName, err)
	}
	return lvn
}

// setObservedAt rewrites when the agent last wrote lvn's status.
func setObservedAt(t *testing.T, lvn *v1alpha1.LocalVolumeNode, at metav1.Time) {
	t.Helper()
	lvn.Status.ObservedAt = at
	if err := envClient.Status().Update(envtestCtx, lvn); err != nil {
		t.Fatalf("setting LocalVolumeNode %s observedAt: %v", lvn.Name, err)
	}
}

// selectOtherNodes points the pool's nodeSelector at a label no fixture
// Node carries.
func selectOtherNodes(t *testing.T, name string) {
	t.Helper()
	var pool v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pool); err != nil {
		t.Fatal(err)
	}
	pool.Spec.NodeSelector = map[string]string{"example.com/elsewhere": "yes"}
	if err := envClient.Update(envtestCtx, &pool); err != nil {
		t.Fatal(err)
	}
}

func getNode(t *testing.T, name string) *corev1.Node {
	t.Helper()
	var node corev1.Node
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &node); err != nil {
		t.Fatalf("reading Node %s: %v", name, err)
	}
	return &node
}

// resourceMustParse is resource.MustParse: it panics on a literal that
// does not parse, which is the right failure for the fixture's
// hard-coded "1Gi".
func resourceMustParse(s string) resource.Quantity { return resource.MustParse(s) }

func createEnvPV(t *testing.T, name string, policy corev1.PersistentVolumeReclaimPolicy, claim *v1alpha1.ClaimRef) *corev1.PersistentVolume {
	t.Helper()
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      corev1.ResourceList{corev1.ResourceStorage: resourceMustParse("1Gi")},
			AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeReclaimPolicy: policy,
			PersistentVolumeSource:        corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "localvolume.k8s.maxf.dev", VolumeHandle: name}},
		},
	}
	if claim != nil {
		pv.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", APIVersion: "v1",
			Namespace: claim.Namespace, Name: claim.Name, UID: types.UID(claim.UID)}
	}
	if err := envClient.Create(envtestCtx, pv); err != nil {
		t.Fatalf("creating PersistentVolume %s: %v", name, err)
	}
	// Envtest PVs carry pv-protection and no controller clears it:
	// strip the finalizer before deleting so cleanup actually removes it.
	t.Cleanup(func() {
		var current corev1.PersistentVolume
		if err := envClient.Get(context.Background(), client.ObjectKey{Name: name}, &current); err != nil {
			return
		}
		current.Finalizers = nil
		_ = envClient.Update(context.Background(), &current)
		_ = envClient.Delete(context.Background(), &current)
	})
	return pv
}

// realRecorder records to the envtest apiserver, so a test can assert the
// event's ADDRESS -- its namespace and involvedObject -- which is the
// whole of the mechanism.
func realRecorder(t *testing.T) record.EventRecorder {
	t.Helper()
	clientset := kubernetes.NewForConfigOrDie(envCfg)
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events("")})
	t.Cleanup(broadcaster.Shutdown)
	return broadcaster.NewRecorder(envScheme, corev1.EventSource{Component: "exhaustion-envtest"})
}

// eventsOn lists the events whose involvedObject is kind/name in the
// namespace ("" for a cluster-scoped object), polling because the
// broadcaster is asynchronous (the orphan e2e's lesson).
func eventsOn(t *testing.T, namespace, kind, name string, want func([]corev1.Event) bool) []corev1.Event {
	t.Helper()
	var last []corev1.Event
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var list corev1.EventList
		err := envClient.List(envtestCtx, &list, client.InNamespace(namespace),
			client.MatchingFields{"involvedObject.kind": kind, "involvedObject.name": name})
		if err != nil {
			t.Fatalf("listing events: %v", err)
		}
		last = list.Items
		if want(last) {
			return last
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("eventsOn %s/%s %q: timed out after 15s waiting for the wanted event; events seen: %+v", namespace, kind, name, last)
	return last
}
