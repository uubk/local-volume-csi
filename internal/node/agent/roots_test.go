// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

func missingRoot() fakeResult {
	return fakeResult{err: fmt.Errorf("/opt/default: %w", quota.ErrPathMissing)}
}

func poolRoots(t *testing.T, c client.Client) []v1alpha1.PoolRootRecord {
	t.Helper()
	var lvn v1alpha1.LocalVolumeNode
	if err := c.Get(context.Background(), client.ObjectKey{Name: "worker-07"}, &lvn); err != nil {
		t.Fatalf("get LocalVolumeNode: %v", err)
	}
	return lvn.Status.PoolRoots
}

// lvnWithRoot is a LocalVolumeNode left by an earlier pass that recorded
// /opt/default.
func lvnWithRoot(firstSeen time.Time) *v1alpha1.LocalVolumeNode {
	return &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-07"},
		Status: v1alpha1.LocalVolumeNodeStatus{
			PoolRoots: []v1alpha1.PoolRootRecord{{
				Path: "/opt/default", FirstSeenAt: metav1.NewTime(firstSeen),
			}},
		},
	}
}

func TestReconcileCreatesAMissingRootOnAFreshNode(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{
		results: map[string]fakeResult{"/opt/default": missingRoot()},
		created: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}},
	}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if len(fs.createCalls) != 1 || fs.createCalls[0] != "/opt/default" {
		t.Errorf("CreateRoot calls = %v, want one for /opt/default", fs.createCalls)
	}
	if cond := readyCondition(t, c, "worker-07"); cond.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s (%s: %s), want True once the root exists", cond.Status, cond.Reason, cond.Message)
	}
	if roots := poolRoots(t, c); len(roots) != 1 || roots[0].Path != "/opt/default" || roots[0].FirstSeenAt.IsZero() {
		t.Errorf("poolRoots = %+v, want /opt/default recorded with a timestamp", roots)
	}
}

// The record is what stops a second create, so a usable root has to be
// recorded whoever made it, and a second pass after it vanishes must refuse.
func TestReconcileRefusesToRecreateARecordedRoot(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if len(fs.createCalls) != 0 {
		t.Fatalf("CreateRoot calls = %v on an existing root, want none", fs.createCalls)
	}

	fs.results["/opt/default"] = missingRoot()
	fs.created = map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	if len(fs.createCalls) != 0 {
		t.Errorf("CreateRoot calls = %v, want none for a root this node has had", fs.createCalls)
	}
	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPoolRootLost {
		t.Errorf("Ready = %s/%s, want False/%s", cond.Status, cond.Reason, ReasonPoolRootLost)
	}
	if roots := poolRoots(t, c); len(roots) != 1 {
		t.Errorf("poolRoots = %+v, want the record kept while the root is missing", roots)
	}
}

func TestReconcileRefusesARootUnderAssignedVolumes(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	volume := volumeOn("pvc-1", "worker-07", "default", 1<<30)
	fs := &fakeFilesystem{
		results: map[string]fakeResult{"/opt/default": missingRoot()},
		created: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}},
	}

	r, c := newReconciler(t, fs, node, &pool, volume)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if len(fs.createCalls) != 0 {
		t.Errorf("CreateRoot calls = %v, want none with a volume assigned under the root", fs.createCalls)
	}
	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPoolRootLost {
		t.Errorf("Ready = %s/%s, want False/%s", cond.Status, cond.Reason, ReasonPoolRootLost)
	}
}

// A volume of another pool, or of the same pool on another node, says
// nothing about this root.
func TestReconcileCreatesDespiteUnrelatedVolumes(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{
		results: map[string]fakeResult{"/opt/default": missingRoot()},
		created: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}},
	}

	r, _ := newReconciler(t, fs, node, &pool,
		volumeOn("pvc-1", "worker-08", "default", 1<<30),
		volumeOn("pvc-2", "worker-07", "other", 1<<30))
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(fs.createCalls) != 1 {
		t.Errorf("CreateRoot calls = %v, want one", fs.createCalls)
	}
}

func TestReconcileReportsARefusedCreateAsPoolPathMissing(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{
		results:   map[string]fakeResult{"/opt/default": missingRoot()},
		createErr: fmt.Errorf("/opt is not a mount point: %w", quota.ErrPathMissing),
	}

	r, c := newReconciler(t, fs, node, &pool)
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	cond := readyCondition(t, c, "worker-07")
	if cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPoolPathMissing {
		t.Errorf("Ready = %s/%s, want False/%s", cond.Status, cond.Reason, ReasonPoolPathMissing)
	}
	if roots := poolRoots(t, c); len(roots) != 0 {
		t.Errorf("poolRoots = %+v, want nothing recorded for a root that never existed", roots)
	}
}

// The identity fault paths publish no records of their own; the existing
// ones must survive them.
func TestReconcileKeepsRecordsThroughAnIdentityFault(t *testing.T) {
	node := testNode("worker-07", map[string]string{})
	pool := testPool("default", nil, "example.com/stable-id")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}
	firstSeen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	r, c := newReconciler(t, fs, node, &pool, lvnWithRoot(firstSeen))
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if cond := readyCondition(t, c, "worker-07"); cond.Reason != ReasonNodeIdentityUnresolved {
		t.Fatalf("reason = %q, want the identity fault this test is about", cond.Reason)
	}
	roots := poolRoots(t, c)
	if len(roots) != 1 || !roots[0].FirstSeenAt.Time.Equal(firstSeen) {
		t.Errorf("poolRoots = %+v, want the record from %s kept", roots, firstSeen)
	}
}

// A usable root that is already recorded keeps its first timestamp.
func TestReconcileKeepsTheFirstSeenTimestamp(t *testing.T) {
	node := testNode("worker-07", map[string]string{"kubernetes.io/hostname": "worker-07"})
	pool := testPool("default", nil, "")
	fs := &fakeFilesystem{results: map[string]fakeResult{"/opt/default": {facts: *facts512GiB()}}}
	firstSeen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	r, c := newReconciler(t, fs, node, &pool, lvnWithRoot(firstSeen))
	if _, err := r.Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	roots := poolRoots(t, c)
	if len(roots) != 1 || !roots[0].FirstSeenAt.Time.Equal(firstSeen) {
		t.Errorf("poolRoots = %+v, want firstSeenAt %s unchanged", roots, firstSeen)
	}
}

func TestMergeRootsKeepsTheEarlierTimestamp(t *testing.T) {
	early := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	late := metav1.NewTime(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	got := mergeRoots(
		[]v1alpha1.PoolRootRecord{{Path: "/b", FirstSeenAt: late}, {Path: "/a", FirstSeenAt: late}},
		[]v1alpha1.PoolRootRecord{{Path: "/a", FirstSeenAt: early}},
	)
	if len(got) != 2 || got[0].Path != "/a" || got[1].Path != "/b" {
		t.Fatalf("mergeRoots = %+v, want /a and /b sorted by path", got)
	}
	if !got[0].FirstSeenAt.Equal(&early) {
		t.Errorf("/a firstSeenAt = %s, want the earlier %s", got[0].FirstSeenAt, early)
	}
}
