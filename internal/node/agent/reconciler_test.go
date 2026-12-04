// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}
	return scheme
}

// newReconciler wires a reconciler over a fake client seeded with objs.
func newReconciler(t *testing.T, fs PoolFilesystem, objs ...client.Object) (*NodeReconciler, client.Client) {
	t.Helper()
	scheme := newTestScheme(t)
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).
		Build()

	return &NodeReconciler{
		Client:       c,
		APIReader:    c,
		Scheme:       scheme,
		FS:           fs,
		NodeName:     "worker-07",
		ResyncPeriod: 60 * time.Second,
	}, c
}

func readyCondition(t *testing.T, c client.Client, name string) *metav1.Condition {
	t.Helper()
	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, &lvn); err != nil {
		t.Fatalf("get LocalVolumeNode: %v", err)
	}
	cond := meta.FindStatusCondition(lvn.Status.Conditions, ConditionReady)
	if cond == nil {
		t.Fatalf("no Ready condition on %s", name)
	}
	return cond
}

func TestReconcilePublishesCapacity(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/default": {facts: *facts512GiB()},
	}}

	r, c := newReconciler(t, fs, node, &pool)

	result, err := r.Reconcile(context.Background(), reconcile.Request{})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if result.RequeueAfter != 60*time.Second {
		t.Errorf("RequeueAfter = %v, want 60s — capacity changes with no API event, so the timer is the only refresh", result.RequeueAfter)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get LocalVolumeNode: %v", err)
	}
	if lvn.Status.NodeID != "worker-07" {
		t.Errorf("nodeID = %q, want worker-07", lvn.Status.NodeID)
	}
	if lvn.Status.PoolCount != 1 || len(lvn.Status.Pools) != 1 {
		t.Fatalf("poolCount = %d, pools = %d, want 1 and 1", lvn.Status.PoolCount, len(lvn.Status.Pools))
	}
	if lvn.Status.CapacityBytes != 512<<30 {
		t.Errorf("capacityBytes = %d, want %d", lvn.Status.CapacityBytes, int64(512<<30))
	}
	if lvn.Status.ObservedAt.IsZero() {
		t.Error("observedAt is zero; a status with no timestamp cannot be judged stale")
	}

	if cond := readyCondition(t, c, "worker-07"); cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s (%s: %s), want True", cond.Status, cond.Reason, cond.Message)
	}
}

// The ownerReference is what garbage-collects this object when the Node is
// deleted, so there is no reaper for this CRD.
func TestReconcileSetsOwnerReferenceToNode(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(lvn.Status.Conditions) == 0 {
		t.Fatal("no conditions written")
	}
	owners := lvn.GetOwnerReferences()
	if len(owners) != 1 {
		t.Fatalf("ownerReferences = %d, want 1", len(owners))
	}
	if owners[0].Kind != "Node" || owners[0].Name != "worker-07" || owners[0].UID != node.UID {
		t.Errorf("ownerReference = %+v, want Node/worker-07 with the node's UID", owners[0])
	}
}

// An unusable pool fails the node-level condition and names the pool, but
// its entry still appears in status.pools with capacity zeroed.
func TestReconcileUnusablePoolFailsReadyAndNamesIt(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("broken", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/broken": {err: quota.ErrQuotaEnforcementDisabled},
	}}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile returned an error, want the fault reported in status: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s, want False", cond.Status)
	}
	if cond.Reason != ReasonQuotaEnforcementDisabled {
		t.Errorf("reason = %q, want %q", cond.Reason, ReasonQuotaEnforcementDisabled)
	}
	if !strings.Contains(cond.Message, "broken") {
		t.Errorf("message %q does not name the failing pool", cond.Message)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(lvn.Status.Pools) != 1 {
		t.Fatalf("pools = %d, want the unusable pool still listed", len(lvn.Status.Pools))
	}
	if lvn.Status.Pools[0].TotalBytes != 0 {
		t.Errorf("unusable pool totalBytes = %d, want 0", lvn.Status.Pools[0].TotalBytes)
	}
}

// One bad pool among several fails the whole node — staying Ready while
// silently serving nothing from one pool is the silent non-enforcement
// the pool-usable gate exists to prevent.
func TestReconcileOneBadPoolAmongManyFailsTheNode(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	good := testPool("good", nil, "")
	bad := testPool("bad", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/good": {facts: *facts512GiB()},
		"/opt/bad":  {err: quota.ErrNotXFS},
	}}

	r, c := newReconciler(t, fs, node, &good, &bad)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonNotXFS {
		t.Errorf("Ready = %s/%s, want False/NotXFS", cond.Status, cond.Reason)
	}
}

// A node stuck on an identity fault must not republish a status with no
// observedAt forever — that lands in the same undebuggable place as a dead
// agent. The pool was selected and is known, so it must still
// be named even though it was never inspected.
func TestReconcileMissingIdentityLabelIsNotReady(t *testing.T) {
	node := testNode("worker-07", map[string]string{})
	pool := testPool("default", nil, "example.com/stable-id")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonNodeIdentityUnresolved {
		t.Errorf("Ready = %s/%s, want False/NodeIdentityUnresolved", cond.Status, cond.Reason)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if lvn.Status.ObservedAt.IsZero() {
		t.Error("observedAt is zero on the NodeIdentityUnresolved fault path; " +
			"the object would republish every resync with no way to tell it apart from a wedged agent")
	}
	if len(lvn.Status.Pools) != 1 || lvn.Status.Pools[0].Name != "default" {
		t.Errorf("pools = %+v, want the selected pool named even though it was never inspected", lvn.Status.Pools)
	}
	if lvn.Status.NodeID != "" {
		t.Errorf("nodeID = %q, want empty — by definition there is no resolved identity here", lvn.Status.NodeID)
	}
}

// Two pools assigned to this node that disagree on nodeIdentityKey is a
// configuration fault raised before identity resolution even runs, but the
// same staleness argument applies: the pools are known and must be named,
// and observedAt must move.
func TestReconcileConflictingIdentityKeyIsNotReady(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	first := testPool("alpha", nil, "kubernetes.io/hostname")
	second := testPool("beta", nil, "example.com/stable-id")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/alpha": {facts: *facts512GiB()},
		"/opt/beta":  {facts: *facts512GiB()},
	}}

	r, c := newReconciler(t, fs, node, &first, &second)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonConflictingNodeIdentityKey {
		t.Errorf("Ready = %s/%s, want False/ConflictingNodeIdentityKey", cond.Status, cond.Reason)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if lvn.Status.ObservedAt.IsZero() {
		t.Error("observedAt is zero on the ConflictingNodeIdentityKey fault path")
	}
	if len(lvn.Status.Pools) != 2 {
		t.Fatalf("pools = %d, want both selected pools named even though neither was inspected", len(lvn.Status.Pools))
	}
	if lvn.Status.Pools[0].Name != "alpha" || lvn.Status.Pools[1].Name != "beta" {
		t.Errorf("pools = %+v, want alpha and beta named", lvn.Status.Pools)
	}
	if lvn.Status.NodeID != "" {
		t.Errorf("nodeID = %q, want empty — the identity key itself is in dispute", lvn.Status.NodeID)
	}
}

// A node in no pool's selector is correctly configured with nothing to do.
func TestReconcileNoPoolsIsReadyWithZeroCapacity(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("ssd", map[string]string{"disk": "ssd"}, "")
	fs := &fakeFilesystem{}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s (%s), want True — a node outside every selector is fine", cond.Status, cond.Reason)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if lvn.Status.PoolCount != 0 || lvn.Status.CapacityBytes != 0 {
		t.Errorf("poolCount/capacity = %d/%d, want 0/0", lvn.Status.PoolCount, lvn.Status.CapacityBytes)
	}
}

// The readiness probe must track the last reconcile: the pod
// shows 0/1 Running while the agent stays alive to explain itself.
func TestReadyCheckTracksLastReconcile(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("broken", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/broken": {err: quota.ErrNotXFS},
	}}

	r, _ := newReconciler(t, fs, node, &pool)

	// Before any reconcile the agent has not proven itself usable.
	if err := r.ReadyCheck(&http.Request{}); err == nil {
		t.Error("ReadyCheck passed before the first reconcile, want failure")
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := r.ReadyCheck(&http.Request{}); err == nil {
		t.Error("ReadyCheck passed with an unusable pool, want failure")
	}

	// Fix the filesystem and reconcile again.
	fs.results["/opt/broken"] = fakeResult{facts: *facts512GiB()}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := r.ReadyCheck(&http.Request{}); err != nil {
		t.Errorf("ReadyCheck failed after the pool became usable: %v", err)
	}
}

// Repeated reconciles with unchanged state must not move lastTransitionTime,
// or the one signal that says WHEN a node broke is destroyed every 60s.
func TestReconcilePreservesLastTransitionTime(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}

	// Backdate the stored condition directly, then read it back through the
	// same fake-client round trip the assertion below will use, so the
	// reference value reflects whatever precision the storage path applies.
	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	cond := meta.FindStatusCondition(lvn.Status.Conditions, ConditionReady)
	if cond == nil {
		t.Fatal("no Ready condition to backdate")
	}
	cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	if err := c.Status().Update(context.Background(), &lvn); err != nil {
		t.Fatalf("backdating status: %v", err)
	}
	historical := readyCondition(t, c, "worker-07").LastTransitionTime

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	got := readyCondition(t, c, "worker-07").LastTransitionTime

	if !got.Equal(&historical) {
		t.Errorf("lastTransitionTime moved from %v to %v with no state change", historical, got)
	}
}

// The reconciler must scan for duplicate identities through the uncached
// APIReader. In production the Client's Node cache is field-selector-
// restricted to this node, so a scan through it would return only
// ourselves and the split-brain check would silently never fire.
func TestReconcileScansForDuplicatesThroughAPIReader(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "shared-identity"})
	peer := testNode("worker-12", map[string]string{key: "shared-identity"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)

	// Stands in for the field-selector-restricted cache: this node only.
	cached := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).
		Build()

	// Stands in for the APIReader: the whole cluster, peer included.
	uncached := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(node, peer).
		Build()

	r := &NodeReconciler{
		Client:    cached,
		APIReader: uncached,
		Scheme:    scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:     "worker-07",
		ResyncPeriod: 60 * time.Second,
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, cached, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonDuplicateNodeIdentity {
		t.Errorf("Ready = %s/%s, want False/DuplicateNodeIdentity — "+
			"the duplicate scan is not reading through APIReader",
			cond.Status, cond.Reason)
	}

	// On DuplicateNodeIdentity the conflicting value is known — it is this
	// node's own label — so it must be published rather than left blank.
	var lvn v1alpha1.LocalVolumeNode
	if err := cached.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if lvn.Status.NodeID != "shared-identity" {
		t.Errorf("nodeID = %q, want the conflicting value %q", lvn.Status.NodeID, "shared-identity")
	}
	if lvn.Status.ObservedAt.IsZero() {
		t.Error("observedAt is zero on the DuplicateNodeIdentity fault path")
	}
	if len(lvn.Status.Pools) != 1 || lvn.Status.Pools[0].Name != "default" {
		t.Errorf("pools = %+v, want the selected pool named", lvn.Status.Pools)
	}
}

// The scan is an uncached cluster-wide List. It must run on the first
// reconcile and then not again until its own interval elapses — the
// resync period is far too fast for a check whose answer changes almost
// never.
func TestReconcileThrottlesTheDuplicateScan(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "shared-identity"})
	peer := testNode("worker-12", map[string]string{key: "shared-identity"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).Build()

	counting := &countingReader{Reader: fake.NewClientBuilder().
		WithScheme(scheme).WithObjects(node, peer).Build()}

	r := &NodeReconciler{
		Client: cached, APIReader: counting, Scheme: scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:              "worker-07",
		ResyncPeriod:          60 * time.Second,
		DuplicateScanInterval: time.Hour,
	}

	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	if counting.lists != 1 {
		t.Errorf("Node LISTs = %d across 3 reconciles, want 1 — the scan is not throttled", counting.lists)
	}

	// The cached verdict must still be reported, not silently dropped.
	cond := readyCondition(t, cached, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonDuplicateNodeIdentity {
		t.Errorf("Ready = %s/%s, want False/DuplicateNodeIdentity on every reconcile, not just the scanning one",
			cond.Status, cond.Reason)
	}
}

// Once the interval elapses the scan runs again — a duplicate that appears
// later must still be caught, which is what "at startup" alone would miss.
func TestReconcileRescansAfterTheInterval(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "solo"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).Build()
	counting := &countingReader{Reader: fake.NewClientBuilder().
		WithScheme(scheme).WithObjects(node).Build()}

	r := &NodeReconciler{
		Client: cached, APIReader: counting, Scheme: scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:              "worker-07",
		ResyncPeriod:          60 * time.Second,
		DuplicateScanInterval: time.Hour,
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	// Backdate the scan clock rather than sleeping — metav1/wall-clock
	// waits are how two tests in the previous subsystem ended up unable to
	// observe what they asserted.
	r.lastDuplicateScan = time.Now().Add(-2 * time.Hour)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if counting.lists != 2 {
		t.Errorf("Node LISTs = %d, want 2 — the scan did not re-run after its interval", counting.lists)
	}
}

// The documented recovery for a split brain is relabelling one node. The
// cached duplicate verdict must not outlive the identity it was computed
// for: relabelling away from the collision must clear it immediately, not
// after up to DuplicateScanInterval of reporting a stale
// DuplicateNodeIdentity naming a value the node no longer carries.
func TestReconcileRelabelingAwayFromCollisionClearsCachedFaultImmediately(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "shared-identity"})
	peer := testNode("worker-12", map[string]string{key: "shared-identity"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).Build()
	uncached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, peer).Build()

	r := &NodeReconciler{
		Client: cached, APIReader: uncached, Scheme: scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:              "worker-07",
		ResyncPeriod:          60 * time.Second,
		DuplicateScanInterval: time.Hour,
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if cond := readyCondition(t, cached, "worker-07"); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonDuplicateNodeIdentity {
		t.Fatalf("Ready = %s/%s after first reconcile, want False/DuplicateNodeIdentity", cond.Status, cond.Reason)
	}

	// Relabel the node to an identity the peer does not share, WITHOUT
	// advancing the clock past DuplicateScanInterval — the interval alone
	// must not be what clears this.
	var stored corev1.Node
	if err := uncached.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &stored); err != nil {
		t.Fatalf("get node: %v", err)
	}
	stored.Labels[key] = "worker-07-only"
	if err := uncached.Update(context.Background(), &stored); err != nil {
		t.Fatalf("relabel node: %v", err)
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if cond := readyCondition(t, cached, "worker-07"); cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s/%s after relabelling away from the collision, want True — "+
			"a cached duplicate verdict must not outlive the identity it was computed for",
			cond.Status, cond.Reason)
	}
}

// The reverse direction: a node relabelled INTO a collision must be caught
// on the very next reconcile, not left undetected for up to
// DuplicateScanInterval just because the cached verdict from before the
// relabel was clean.
func TestReconcileRelabelingIntoCollisionIsDetectedImmediately(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "solo"})
	peer := testNode("worker-12", map[string]string{key: "peer-identity"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).Build()
	uncached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, peer).Build()

	r := &NodeReconciler{
		Client: cached, APIReader: uncached, Scheme: scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:              "worker-07",
		ResyncPeriod:          60 * time.Second,
		DuplicateScanInterval: time.Hour,
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if cond := readyCondition(t, cached, "worker-07"); cond.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %s/%s after first reconcile, want True", cond.Status, cond.Reason)
	}

	// Relabel into the peer's identity, WITHOUT advancing the clock past
	// DuplicateScanInterval.
	var stored corev1.Node
	if err := uncached.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &stored); err != nil {
		t.Fatalf("get node: %v", err)
	}
	stored.Labels[key] = "peer-identity"
	if err := uncached.Update(context.Background(), &stored); err != nil {
		t.Fatalf("relabel node: %v", err)
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if cond := readyCondition(t, cached, "worker-07"); cond.Status != metav1.ConditionFalse || cond.Reason != ReasonDuplicateNodeIdentity {
		t.Errorf("Ready = %s/%s after relabelling into a collision, want False/DuplicateNodeIdentity — "+
			"a reconcile fired the instant the collision appeared and must not report the stale clean verdict",
			cond.Status, cond.Reason)
	}
}

// An API failure during the duplicate scan must not clear a standing
// duplicateFault, and must not advance lastDuplicateScan — otherwise an
// apiserver blip is silently treated as "no duplicate" and the clock
// resets as if a clean scan had actually run.
func TestReconcileDuplicateScanAPIFailureLeavesFaultAndClockUntouched(t *testing.T) {
	const key = "example.com/stable-id"
	node := testNode("worker-07", map[string]string{key: "shared-identity"})
	peer := testNode("worker-12", map[string]string{key: "shared-identity"})
	pool := testPool("default", nil, key)

	scheme := newTestScheme(t)
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(node, &pool).
		WithStatusSubresource(&v1alpha1.LocalVolumeNode{}).Build()
	goodReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, peer).Build()

	r := &NodeReconciler{
		Client: cached, APIReader: goodReader, Scheme: scheme,
		FS: &fakeFilesystem{results: map[string]fakeResult{
			"/opt/default": {facts: *facts512GiB()},
		}},
		NodeName:              "worker-07",
		ResyncPeriod:          60 * time.Second,
		DuplicateScanInterval: time.Hour,
	}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if r.duplicateFault == nil {
		t.Fatal("expected duplicateFault to be set after a successful scan finding a duplicate")
	}
	standingFault := r.duplicateFault

	// Force the next reconcile to attempt a rescan by backdating past the
	// interval, then make that rescan fail like an apiserver blip. Get
	// still succeeds (delegated to goodReader); only List fails.
	backdated := time.Now().Add(-2 * time.Hour)
	r.lastDuplicateScan = backdated
	r.APIReader = &errReader{Reader: goodReader, err: errors.New("apiserver unavailable")}

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err == nil {
		t.Fatal("Reconcile succeeded despite an API failure during the duplicate scan, want an error")
	}

	if r.duplicateFault == nil || r.duplicateFault.Error() != standingFault.Error() {
		t.Errorf("duplicateFault = %v after an API failure, want the standing fault %q preserved",
			r.duplicateFault, standingFault.Error())
	}
	if !r.lastDuplicateScan.Equal(backdated) {
		t.Errorf("lastDuplicateScan moved from %v to %v despite an API failure — "+
			"an apiserver blip must not be treated as a completed clean scan", backdated, r.lastDuplicateScan)
	}
}

// volumeOn builds a LocalVolume owned by one node's IDENTITY -- not by a
// node name, and that distinction is load-bearing here.
func volumeOn(name, nodeID, poolName string, requested int64) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            nodeID,
			PoolName:          poolName,
			Path:              "/opt/" + poolName + "/" + name,
			RequestedBytes:    requested,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:      v1alpha1.VolumePhaseReady,
			UsedBytes:  requested / 2,
			InodeLimit: 2_621_440,
		},
	}
}

func TestReconcilePublishesWhatVolumesBook(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/default": {facts: *facts512GiB()},
	}}

	r, c := newReconciler(t, fs, node, &pool,
		volumeOn("a", "worker-07", "default", 10<<30),
		volumeOn("b", "worker-07", "default", 10<<30),
	)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(lvn.Status.Pools) != 1 {
		t.Fatalf("pools = %d, want 1", len(lvn.Status.Pools))
	}
	if got := lvn.Status.Pools[0].AllocatedBytes; got != 20<<30 {
		t.Errorf("pools[0].allocatedBytes = %d, want %d", got, int64(20<<30))
	}
	if got := lvn.Status.Pools[0].UsedBytes; got != 10<<30 {
		t.Errorf("pools[0].usedBytes = %d, want %d (2 x 5Gi)", got, int64(10<<30))
	}
	if got := lvn.Status.AllocatedBytes; got != 20<<30 {
		t.Errorf("status.allocatedBytes = %d, want %d; the rollup must carry the "+
			"per-pool sum up, since printer columns read the top level "+
			"", got, int64(20<<30))
	}
	if got := lvn.Status.VolumeCount; got != 2 {
		t.Errorf("status.volumeCount = %d, want 2", got)
	}
}

// TestReconcileMatchesVolumesByResolvedIdentityNotNodeName is the reason
// this case exists separately from the one above.
func TestReconcileMatchesVolumesByResolvedIdentityNotNodeName(t *testing.T) {
	node := testNode("worker-07", map[string]string{
		"kubernetes.io/hostname":    "worker-07",
		"topology.example.com/slot": "rack7-slot3",
	})
	pool := testPool("default", nil, "topology.example.com/slot")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/default": {facts: *facts512GiB()},
	}}

	r, c := newReconciler(t, fs, node, &pool,
		volumeOn("a", "rack7-slot3", "default", 10<<30),
		// Same pool, owned by a DIFFERENT node's identity.
		volumeOn("b", "rack7-slot9", "default", 10<<30),
		// Carries the KUBERNETES NODE NAME as its nodeID, which is what a
		// name-matching implementation would pick up. Different sizes for
		// "a" and "c" keep that mistake visible in allocatedBytes.
		volumeOn("c", "worker-07", "default", 6<<30),
	)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if lvn.Status.NodeID != "rack7-slot3" {
		t.Fatalf("nodeID = %q, want rack7-slot3; the fixture is wrong, not the code",
			lvn.Status.NodeID)
	}

	switch got := lvn.Status.Pools[0].AllocatedBytes; got {
	case 10 << 30:
	case 6 << 30:
		t.Fatalf("allocatedBytes = %d: only volume \"c\" was counted, so the filter is "+
			"matching metadata.name (r.NodeName) rather than the resolved identity "+
			"", got)
	case 26 << 30:
		t.Fatalf("allocatedBytes = %d: every volume in the pool was counted, so "+
			"there is no node filter at all -- every node in the cluster would "+
			"report the cluster's whole booking", got)
	default:
		t.Fatalf("allocatedBytes = %d, want %d", got, int64(10<<30))
	}
}

// TestReconcileUnusablePoolStillReportsItsVolumes keeps an unusable pool listed through
// the reconciler, not just through PoolStatusFor.
func TestReconcileUnusablePoolStillReportsItsVolumes(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("broken", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/broken": {err: quota.ErrQuotaEnforcementDisabled},
	}}

	r, c := newReconciler(t, fs, node, &pool,
		volumeOn("a", "worker-07", "broken", 10<<30),
	)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if cond := readyCondition(t, c, "worker-07"); cond.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %s, want False; the fixture is wrong", cond.Status)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := lvn.Status.Pools[0].AllocatedBytes; got != 10<<30 {
		t.Errorf("allocatedBytes = %d, want %d on an uninspectable pool: the volumes "+
			"are still assigned to it and an operator needs to see they are "+
			"stranded there", got, int64(10<<30))
	}
	if got := lvn.Status.Pools[0].AllocatableBytes; got != 0 {
		t.Errorf("allocatableBytes = %d, want 0: capacity is what zeroes on an "+
			"uninspectable pool", got)
	}
}

// TestReconcileIdentityFaultReportsNoVolumeAggregates is the other side of
// With no resolved identity there is no key to match spec.nodeID
// against, so zero is the only honest answer -- unlike the pool-inspection
// fault above, where the identity IS known.
func TestReconcileIdentityFaultReportsNoVolumeAggregates(t *testing.T) {
	// The Node carries no topology.example.com/slot label, so the pool's
	// identity key cannot be resolved.
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "topology.example.com/slot")
	fs := &fakeFilesystem{results: map[string]fakeResult{
		"/opt/default": {facts: *facts512GiB()},
	}}

	r, c := newReconciler(t, fs, node, &pool,
		volumeOn("a", "worker-07", "default", 10<<30),
	)

	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if cond := readyCondition(t, c, "worker-07"); cond.Reason != ReasonNodeIdentityUnresolved {
		t.Fatalf("reason = %q, want %q; the fixture is wrong",
			cond.Reason, ReasonNodeIdentityUnresolved)
	}

	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := lvn.Status.Pools[0].AllocatedBytes; got != 0 {
		t.Fatalf("allocatedBytes = %d, want 0: with no resolved identity there is "+
			"no value to match spec.nodeID against, so any non-zero figure here "+
			"was produced by guessing -- almost certainly by falling back to the "+
			"node name", got)
	}

	// No pool was ever inspected on this path -- ResolveIdentity fails
	// before InodeOversubscription could compare anything. Asserting
	// ReasonWithinEstimate here would claim a
	// comparison that never ran; the condition must instead read Unknown.
	cond := meta.FindStatusCondition(lvn.Status.Conditions, ConditionInodeCapacityOversubscribed)
	if cond == nil {
		t.Fatalf("no %s condition was published", ConditionInodeCapacityOversubscribed)
	}
	if cond.Status != metav1.ConditionUnknown || cond.Reason != ReasonNotEvaluated {
		t.Errorf("condition = %s/%s, want %s/%s: no filesystem was inspected on "+
			"this fault path, so ReasonWithinEstimate would assert a comparison "+
			"that never happened -- a false statement, not a vacuous one",
			cond.Status, cond.Reason, metav1.ConditionUnknown, ReasonNotEvaluated)
	}
}

// TestReconcilePublishesInodeCapacityCondition proves the condition
// reaches the published object in BOTH states.
func TestReconcilePublishesInodeCapacityCondition(t *testing.T) {
	cases := []struct {
		name       string
		volumes    int
		wantStatus metav1.ConditionStatus
		wantReason string
		catches    string
	}{
		{
			name: "within the estimate", volumes: 1,
			wantStatus: metav1.ConditionFalse, wantReason: ReasonWithinEstimate,
			catches: "a condition hardcoded to True, and an implementation that " +
				"writes the condition only when it fires -- an absent condition " +
				"cannot be told from a never-evaluated one",
		},
		{
			name: "oversubscribed", volumes: 200,
			wantStatus: metav1.ConditionTrue, wantReason: ReasonSumOfLimitsExceedsEstimate,
			catches: "a condition never wired into publish() at all, which the row " +
				"above would pass, since an absent condition and a False one are " +
				"different only if something reads them",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := testNode("worker-07",
				map[string]string{"kubernetes.io/hostname": "worker-07"})
			pool := testPool("default", nil, "")
			pool.Spec.InodeOversubscriptionWarnPercent = 100
			fs := &fakeFilesystem{results: map[string]fakeResult{
				"/opt/default": {facts: *facts512GiB()},
			}}

			objs := []client.Object{node, &pool}
			for i := 0; i < tc.volumes; i++ {
				objs = append(objs, volumeOn(
					fmt.Sprintf("v%d", i), "worker-07", "default", 1<<30))
			}

			r, c := newReconciler(t, fs, objs...)
			if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			var lvn v1alpha1.LocalVolumeNode
			if err := c.Get(context.Background(),
				client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
				t.Fatalf("get: %v", err)
			}
			cond := meta.FindStatusCondition(lvn.Status.Conditions,
				ConditionInodeCapacityOversubscribed)
			if cond == nil {
				t.Fatalf("no %s condition was published\ncatches: %s",
					ConditionInodeCapacityOversubscribed, tc.catches)
			}
			if cond.Status != tc.wantStatus || cond.Reason != tc.wantReason {
				t.Fatalf("condition = %s/%s, want %s/%s (message: %q)\ncatches: %s",
					cond.Status, cond.Reason, tc.wantStatus, tc.wantReason,
					cond.Message, tc.catches)
			}

			// The Ready condition must survive alongside it. publish()
			// carries existing conditions forward and merges, and an
			// implementation that assigns the slice instead of merging
			// drops whichever it wrote first.
			if ready := meta.FindStatusCondition(lvn.Status.Conditions,
				ConditionReady); ready == nil {
				t.Error("the Ready condition was lost when the inode condition " +
					"was added; publish() must merge rather than assign")
			}
		})
	}
}
