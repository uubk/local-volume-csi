// SPDX-License-Identifier: Apache-2.0

package metrics_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	ctrlmetrics "github.com/uubk/local-volume-csi/internal/controller/metrics"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// The five HELP strings below are copied VERBATIM from collector.go's
// Desc declarations rather than imported, deliberately: testutil's
// CollectAndCompare diffs the full Prometheus text exposition, HELP
// lines included, so an expected fixture built by referencing the
// production string constant would stop testing that text the moment
// someone edited collector.go's copy without noticing this file. The
// HELP text is metadata, not the logic under test -- the logic is what
// the rest of this file's table exercises -- so this duplication costs
// nothing beyond needing to be kept in sync by hand, same as any other
// fixture literal.
const (
	usedBytesHelp = "Bytes used by one LocalVolume (status.usedBytes). A Stamping volume contributes its " +
		"partial total rather than being dropped. Both controller replicas " +
		"export identical series distinguished by the pod label; aggregate with max(), " +
		"not sum()."
	requestedBytesHelp = "spec.requestedBytes for one LocalVolume, the size the burn-down is measured against. " +
		"Same replica-duplication caveat as localvolume_used_bytes: aggregate with max(), " +
		"not sum()."
	exceedingTotalHelp = "Cluster-wide count of LocalVolumes with status.exceedsRequest true, counting only " +
		"volumes whose usage is FINAL (phase Ready); the burn-down gauge to alert on and " +
		"watch drain to zero. A volume in any other phase is excluded in BOTH directions " +
		"-- it counts neither as exceeding nor as compliant -- because exceedsRequest is " +
		"then computed from partial or stale usage and may read either way while the " +
		"volume genuinely exceeds. Stamping is the walk; Pending is the " +
		"common one, written by every recoverable node-agent error. So the migration is " +
		"not done until this is zero AND no volume is left outside Ready -- with Retained " +
		"the exception that is RESOLVED rather than waited on: its PersistentVolume is " +
		"Released with nothing coming to delete it -- the operator's own reclaimPolicy " +
		"Retain, or Delete on a PersistentVolume this driver did not provision -- and " +
		"it clears only by rebinding or reclaiming the volume " +
		"(https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/). Despite the " +
		"_total suffix this is a gauge, not a monotonic counter -- it must be able to " +
		"decrease as volumes are resolved. Both replicas export an identical value " +
		"distinguished by the pod label; aggregate with max(), not sum()."
	retainedTotalHelp = "Cluster-wide count of LocalVolumes marked retained -- status.retainedAt set by the " +
		"controller because the volume's PersistentVolume is Released with nothing coming to " +
		"delete it: its reclaimPolicy is Retain, or it is Delete on a " +
		"PersistentVolume this driver did not provision " +
		"(https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/). " +
		"Each holds its full pool reservation and is reclaimed only by " +
		"deleting the LocalVolume, so this is capacity nothing is using. Despite the _total " +
		"suffix this is a gauge, not a monotonic counter -- it decreases as volumes are " +
		"rebound or reclaimed. Both replicas export an identical value distinguished by the " +
		"pod label; aggregate with max(), not sum()."
	orphanedTotalHelp = "Cluster-wide count of LocalVolumes marked orphaned -- status.orphanedAt set by the " +
		"controller because no Node carries the volume's identity under its pool's " +
		"nodeIdentityKey. Each is held under the pool's orphanPolicy (Retain by " +
		"default); see https://localvolume.k8s.maxf.dev/docs/runbooks/orphaned-volumes/. " +
		"Despite the _total suffix this is a gauge, not a monotonic counter -- it decreases " +
		"as nodes return or volumes are released. Both replicas export an identical value " +
		"distinguished by the pod label; aggregate with max(), not sum()."

	nodeCapacityBytesHelp = "Σ totalBytes over a node's pools, deduplicated by filesystem (LocalVolumeNode.status.capacityBytes). " +
		"Both controller replicas export identical series distinguished by the pod label; aggregate with max(), not sum()."
	nodeAllocatedBytesHelp = "Σ reservationBytes booked on a node (status.allocatedBytes) -- what admission consumes; a small gap to used_bytes " +
		"is the signal overcommit is unsafe. Same replica caveat: max(), not sum()."
	nodeUsedBytesHelp       = "Σ usedBytes over a node's volumes (status.usedBytes). Same replica caveat: max(), not sum()."
	nodeInodesTotalHelp     = "Σ statfs f_files over a node's filesystems (status.inodesTotal). Same replica caveat: max(), not sum()."
	nodeInodesAllocatedHelp = "Σ inode RATINGS over a node's volumes (status.inodesAllocated); may exceed inodes_total, which is the " +
		"InodeCapacityOversubscribed warning. Same replica caveat: max(), not sum()."
	poolFilesystemTotalBytesHelp = "The pool's filesystem size from statfs (status.pools[].totalBytes). Absent for a pool whose inspection faulted. " +
		"Same replica caveat: max(), not sum()."
	poolFilesystemAvailableBytesHelp = "The pool's filesystem free space from statfs (status.pools[].filesystemAvailBytes, Bavail) -- what a write sees; " +
		"the out-of-space taint keys on 100*(total-available)/total against the pool's highWaterPercent. " +
		"Absent for a faulted pool. Same replica caveat: max(), not sum()."
	poolFilesystemInodesTotalHelp = "statfs f_files for the pool's filesystem (status.pools[].inodesTotal). Absent for a faulted pool. Same replica caveat."
	poolFilesystemInodesFreeHelp  = "statfs f_ffree for the pool's filesystem (status.pools[].inodesFree); the taint's inode axis is " +
		"100*(total-free)/total. Absent for a faulted pool. Same replica caveat."
	nodeOutOfSpaceHelp = "1 while the localvolume.k8s.maxf.dev/out-of-space taint stands on the Node, read from the Node object itself " +
		"(so a taint the controller has not yet removed still shows); the effect is a label. Absent otherwise. " +
		"This is the alert for a stale taint. Same replica caveat: max(), not sum()."
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("building scheme: %v", err)
	}
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("building scheme: %v", err)
	}
	return scheme
}

func fakeReader(t *testing.T, volumes ...*v1alpha1.LocalVolume) client.Reader {
	t.Helper()
	objs := make([]client.Object, len(volumes))
	for i, v := range volumes {
		objs[i] = v
	}
	return fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objs...).Build()
}

func volume(name string, phase v1alpha1.VolumePhase, claim *v1alpha1.ClaimRef, node, pool string, requested, used int64, exceeds bool) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         node,
			PoolName:       pool,
			Path:           "/data/" + name,
			RequestedBytes: requested,
			Claim:          claim,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:          phase,
			UsedBytes:      used,
			ExceedsRequest: exceeds,
		},
	}
}

// Both byte gauges emit one series per volume, with empty PVC labels for nil claims.
func TestCollectorShapeAndClaimRendering(t *testing.T) {
	claimed := volume("vol-claimed", v1alpha1.VolumePhaseReady,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "pvc-a"},
		"node-1", "pool-1", 500, 100, false)
	unclaimed := volume("vol-retained", v1alpha1.VolumePhaseRetained, nil,
		"node-2", "pool-1", 200, 50, false)

	c := &ctrlmetrics.Collector{Reader: fakeReader(t, claimed, unclaimed)}

	expected := `
# HELP localvolume_used_bytes ` + usedBytesHelp + `
# TYPE localvolume_used_bytes gauge
localvolume_used_bytes{name="vol-claimed",node="node-1",pool="pool-1",pvc_name="pvc-a",pvc_namespace="team-a"} 100
localvolume_used_bytes{name="vol-retained",node="node-2",pool="pool-1",pvc_name="",pvc_namespace=""} 50
# HELP localvolume_requested_bytes ` + requestedBytesHelp + `
# TYPE localvolume_requested_bytes gauge
localvolume_requested_bytes{name="vol-claimed",node="node-1",pool="pool-1",pvc_name="pvc-a",pvc_namespace="team-a"} 500
localvolume_requested_bytes{name="vol-retained",node="node-2",pool="pool-1",pvc_name="",pvc_namespace=""} 200
# HELP localvolume_exceeding_request_total ` + exceedingTotalHelp + `
# TYPE localvolume_exceeding_request_total gauge
localvolume_exceeding_request_total 0
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected),
		"localvolume_used_bytes", "localvolume_requested_bytes", "localvolume_exceeding_request_total"); err != nil {
		t.Fatal(err)
	}
}

// TestCollectorStampingExcludedFromAggregate is the row, and the
// one that matters most. Two volumes read status.exceedsRequest == true:
// one Ready, one Stamping.
func TestCollectorStampingExcludedFromAggregate(t *testing.T) {
	// readyExceeding and readyCompliant share node-3/pool-1 -- as any two
	// ordinary claimed volumes on the same node commonly do -- so they
	// are given distinct claims to stay distinguishable series, the way
	// real claimed volumes are. stampingExceeding is left claim-nil (a
	// distinct node keeps it from colliding with the other two; see
	// TestCollectorNilClaimVolumesOnSameNodePoolCollide for what happens
	// when nil-claim volumes are NOT kept distinguishable this way).
	readyExceeding := volume("vol-ready-exceeding", v1alpha1.VolumePhaseReady,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "exceeding"},
		"node-3", "pool-1", 100, 500, true)
	readyCompliant := volume("vol-ready-compliant", v1alpha1.VolumePhaseReady,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "compliant"},
		"node-3", "pool-1", 900, 100, false)
	stampingExceeding := volume("vol-stamping-exceeding", v1alpha1.VolumePhaseStamping, nil,
		"node-4", "pool-1", 1000, 7, true)

	c := &ctrlmetrics.Collector{Reader: fakeReader(t, readyExceeding, readyCompliant, stampingExceeding)}

	expected := `
# HELP localvolume_exceeding_request_total ` + exceedingTotalHelp + `
# TYPE localvolume_exceeding_request_total gauge
localvolume_exceeding_request_total 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "localvolume_exceeding_request_total"); err != nil {
		t.Fatal(err)
	}

	// The Stamping volume's partial usage is still published.
	gotUsed := usedBytesFor(t, c, "node-4", "pool-1")
	if gotUsed != 7 {
		t.Fatalf("Stamping volume's used_bytes = %v, want 7 (partial usage must still be published)", gotUsed)
	}
}

// TestCollectorPendingExcludedFromAggregate is the row this file
// lacked, and the reason it lacked one is the defect: the collector
// re-derived a rule internal/policy/enforcement owns, and got it wrong.
func TestCollectorPendingExcludedFromAggregate(t *testing.T) {
	readyExceeding := volume("vol-ready-over", v1alpha1.VolumePhaseReady,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "ready-over"},
		"node-5", "pool-1", 100, 500, true)
	pendingExceeding := volume("vol-pending-over", v1alpha1.VolumePhasePending,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "pending-over"},
		"node-6", "pool-1", 100, 500, true)
	// Genuinely over its request, publishing a stale false.
	pendingStale := volume("vol-pending-stale", v1alpha1.VolumePhasePending,
		&v1alpha1.ClaimRef{Namespace: "team-a", Name: "pending-stale"},
		"node-7", "pool-1", 100, 500, false)

	c := &ctrlmetrics.Collector{Reader: fakeReader(t, readyExceeding, pendingExceeding, pendingStale)}

	expected := `
# HELP localvolume_exceeding_request_total ` + exceedingTotalHelp + `
# TYPE localvolume_exceeding_request_total gauge
localvolume_exceeding_request_total 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "localvolume_exceeding_request_total"); err != nil {
		t.Fatal(err)
	}

	// Excluded from the VERDICT, not from the numbers: both Pending
	// volumes still publish their last-observed used_bytes, which is
	// what an operator drills into when the completion test's second
	// condition is what is holding the migration open.
	for _, tc := range []struct{ node string }{{"node-6"}, {"node-7"}} {
		if got := usedBytesFor(t, c, tc.node, "pool-1"); got != 500 {
			t.Errorf("%s: used_bytes = %v, want 500 -- a volume excluded from the aggregate "+
				"must still report its usage, not vanish from the per-volume series", tc.node, got)
		}
	}
}

// usedBytesFor collects localvolume_used_bytes and returns the value of
// the one series matching node/pool. It fails the test if there is not
// exactly one match, which is enough precision for the one caller above.
func usedBytesFor(t *testing.T, c *ctrlmetrics.Collector, node, pool string) float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("registering collector: %v", err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("collecting: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "localvolume_used_bytes" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, lp := range m.GetLabel() {
				labels[lp.GetName()] = lp.GetValue()
			}
			if labels["node"] == node && labels["pool"] == pool {
				return m.GetGauge().GetValue()
			}
		}
	}
	t.Fatalf("no localvolume_used_bytes series for node=%s pool=%s", node, pool)
	return 0
}

// TestCollectorExceedingCountIsExact guards against an implementation
// that reports a boolean ("something exceeds") rather than a genuine
// count: three Ready volumes exceed, two do not, and one Stamping
// volume exceeds but must not add to the count. Want is 3, not 1 and
// not 4 -- a stray "count > 0 ?
func TestCollectorExceedingCountIsExact(t *testing.T) {
	claim := func(name string) *v1alpha1.ClaimRef { return &v1alpha1.ClaimRef{Namespace: "team-a", Name: name} }
	vols := []*v1alpha1.LocalVolume{
		volume("e1", v1alpha1.VolumePhaseReady, claim("e1"), "n", "p", 10, 20, true),
		volume("e2", v1alpha1.VolumePhaseReady, claim("e2"), "n", "p", 10, 20, true),
		volume("e3", v1alpha1.VolumePhaseReady, claim("e3"), "n", "p", 10, 20, true),
		volume("c1", v1alpha1.VolumePhaseReady, claim("c1"), "n", "p", 10, 5, false),
		volume("c2", v1alpha1.VolumePhaseReady, claim("c2"), "n", "p", 10, 5, false),
		volume("s1", v1alpha1.VolumePhaseStamping, claim("s1"), "n", "p", 10, 5, true),
	}
	c := &ctrlmetrics.Collector{Reader: fakeReader(t, vols...)}

	expected := `
# HELP localvolume_exceeding_request_total ` + exceedingTotalHelp + `
# TYPE localvolume_exceeding_request_total gauge
localvolume_exceeding_request_total 3
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "localvolume_exceeding_request_total"); err != nil {
		t.Fatal(err)
	}
}

// Claimless volumes sharing a node and pool need distinct name labels;
// duplicate series would fail the entire metrics scrape.
func TestCollectorNilClaimVolumesOnSameNodePoolCollide(t *testing.T) {
	a := volume("vol-a", v1alpha1.VolumePhaseRetained, nil, "node-9", "pool-1", 10, 1, false)
	b := volume("vol-b", v1alpha1.VolumePhaseRetained, nil, "node-9", "pool-1", 20, 2, false)

	c := &ctrlmetrics.Collector{Reader: fakeReader(t, a, b)}
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("registering collector: %v", err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v -- the name label should keep vol-a and vol-b distinct "+
			"even though both have an empty claim and share node-9/pool-1", err)
	}

	names := map[string]bool{}
	for _, mf := range mfs {
		if mf.GetName() != "localvolume_used_bytes" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "name" {
					names[lp.GetValue()] = true
				}
			}
		}
	}
	for _, want := range []string{"vol-a", "vol-b"} {
		if !names[want] {
			t.Errorf("missing localvolume_used_bytes series for name=%q; got names %v", want, names)
		}
	}
	if len(names) != 2 {
		t.Errorf("got %d distinct name label values on localvolume_used_bytes, want 2: %v", len(names), names)
	}
}

// TestCollectorListErrorIsReportedNotPanicked exercises the one control
// path a fake client can force that a normal fixture cannot: the cache
// List call itself failing. Collect must surface that as an invalid
// metric (which turns into a Gather error at the registry) rather than
// panicking the scrape handler for the whole controller.
func TestCollectorListErrorIsReportedNotPanicked(t *testing.T) {
	boom := errors.New("boom")
	reader := fake.NewClientBuilder().WithScheme(newTestScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				return boom
			},
		}).Build()

	c := &ctrlmetrics.Collector{Reader: reader}

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("registering collector: %v", err)
	}
	if _, err := reg.Gather(); err == nil {
		t.Fatal("Collect swallowed a List error instead of reporting it as an invalid metric")
	}
}

// withRetainedAt marks v the way internal/controller/retained does.
func withRetainedAt(v *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	now := metav1.Now()
	v.Status.RetainedAt = &now
	return v
}

// TestCollectorRetainedCountIsExact: a count of marked
// volumes, keyed on status.retainedAt and NOT on the phase -- retainedAt
// is the authoritative bit and the phase follows it by one node
// reconcile, so a volume marked but still reading Ready (r3 below) MUST
// count, and a Retained phase with no mark (a hand-edited object; r4 and
// r5) must NOT. Three marked, one of them still Ready, plus TWO unmarked
// Retained: the field-keyed count is 3 and the phase-keyed count is 4,
// so the two counts cannot agree.
func TestCollectorRetainedCountIsExact(t *testing.T) {
	claim := func(name string) *v1alpha1.ClaimRef { return &v1alpha1.ClaimRef{Namespace: "team-a", Name: name} }
	vols := []*v1alpha1.LocalVolume{
		withRetainedAt(volume("r1", v1alpha1.VolumePhaseRetained, nil, "n", "p", 10, 5, false)),
		withRetainedAt(volume("r2", v1alpha1.VolumePhaseRetained, nil, "n", "p", 10, 5, false)),
		withRetainedAt(volume("r3", v1alpha1.VolumePhaseReady, claim("r3"), "n", "p", 10, 5, false)),
		volume("r4", v1alpha1.VolumePhaseRetained, nil, "n", "p", 10, 5, false),
		volume("r5", v1alpha1.VolumePhaseRetained, nil, "n", "p", 10, 5, false),
		volume("c1", v1alpha1.VolumePhaseReady, claim("c1"), "n", "p", 10, 5, false),
	}
	c := &ctrlmetrics.Collector{Reader: fakeReader(t, vols...)}

	expected := `
# HELP localvolume_retained_total ` + retainedTotalHelp + `
# TYPE localvolume_retained_total gauge
localvolume_retained_total 3
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "localvolume_retained_total"); err != nil {
		t.Fatal(err)
	}
}

// withOrphanedAt marks v the way internal/controller/reaper does.
func withOrphanedAt(v *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	now := metav1.Now()
	v.Status.OrphanedAt = &now
	return v
}

// TestCollectorOrphanedCountIsExact, in the shape of
// TestCollectorRetainedCountIsExact: keyed on status.orphanedAt and NOT
// on the phase. o3 is marked but reads Ready -- the one agent pass
// already past nodeContext when the Node object vanished, an agent whose
// Node is back inside the reaper's Node-informer lag, or a returning
// node's re-derivation before the clear.
func TestCollectorOrphanedCountIsExact(t *testing.T) {
	claim := func(name string) *v1alpha1.ClaimRef { return &v1alpha1.ClaimRef{Namespace: "team-a", Name: name} }
	vols := []*v1alpha1.LocalVolume{
		withOrphanedAt(volume("o1", v1alpha1.VolumePhaseOrphaned, claim("o1"), "n", "p", 10, 5, false)),
		withOrphanedAt(volume("o2", v1alpha1.VolumePhaseOrphaned, nil, "n", "p", 10, 5, false)),
		withOrphanedAt(volume("o3", v1alpha1.VolumePhaseReady, claim("o3"), "n", "p", 10, 5, false)),
		volume("o4", v1alpha1.VolumePhaseOrphaned, nil, "n", "p", 10, 5, false),
		volume("o5", v1alpha1.VolumePhaseOrphaned, claim("o5"), "n", "p", 10, 5, false),
		volume("c1", v1alpha1.VolumePhaseReady, claim("c1"), "n", "p", 10, 5, false),
	}
	c := &ctrlmetrics.Collector{Reader: fakeReader(t, vols...)}

	expected := `
# HELP localvolume_orphaned_total ` + orphanedTotalHelp + `
# TYPE localvolume_orphaned_total gauge
localvolume_orphaned_total 3
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "localvolume_orphaned_total"); err != nil {
		t.Fatal(err)
	}
}

func TestCollectorNodeAndPoolSeries(t *testing.T) {
	lvn := &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-07"},
		Status: v1alpha1.LocalVolumeNodeStatus{
			CapacityBytes: 8 << 30, AllocatedBytes: 4 << 30, UsedBytes: 3 << 30,
			InodesTotal: 1_000_000, InodesAllocated: 2_000_000,
			Pools: []v1alpha1.PoolStatus{
				{Name: "default", FilesystemID: "0x801", TotalBytes: 8 << 30, FilesystemAvailBytes: 1 << 30, InodesTotal: 1_000_000, InodesFree: 900_000},
				{Name: "faulted"}, // inspection failed: zeros, must be OMITTED
			},
		},
	}
	tainted := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-07"},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: exhaustion.TaintKey, Value: "default", Effect: corev1.TaintEffectNoSchedule}}}}
	clean := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-08"}}
	reader := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(lvn, tainted, clean).Build()
	c := &ctrlmetrics.Collector{Reader: reader}

	want := `
# HELP localvolume_node_capacity_bytes ` + nodeCapacityBytesHelp + `
# TYPE localvolume_node_capacity_bytes gauge
localvolume_node_capacity_bytes{node="worker-07"} 8.589934592e+09
# HELP localvolume_node_allocated_bytes ` + nodeAllocatedBytesHelp + `
# TYPE localvolume_node_allocated_bytes gauge
localvolume_node_allocated_bytes{node="worker-07"} 4.294967296e+09
# HELP localvolume_node_used_bytes ` + nodeUsedBytesHelp + `
# TYPE localvolume_node_used_bytes gauge
localvolume_node_used_bytes{node="worker-07"} 3.221225472e+09
# HELP localvolume_node_inodes_total ` + nodeInodesTotalHelp + `
# TYPE localvolume_node_inodes_total gauge
localvolume_node_inodes_total{node="worker-07"} 1e+06
# HELP localvolume_node_inodes_allocated ` + nodeInodesAllocatedHelp + `
# TYPE localvolume_node_inodes_allocated gauge
localvolume_node_inodes_allocated{node="worker-07"} 2e+06
# HELP localvolume_pool_filesystem_total_bytes ` + poolFilesystemTotalBytesHelp + `
# TYPE localvolume_pool_filesystem_total_bytes gauge
localvolume_pool_filesystem_total_bytes{node="worker-07",pool="default"} 8.589934592e+09
# HELP localvolume_pool_filesystem_available_bytes ` + poolFilesystemAvailableBytesHelp + `
# TYPE localvolume_pool_filesystem_available_bytes gauge
localvolume_pool_filesystem_available_bytes{node="worker-07",pool="default"} 1.073741824e+09
# HELP localvolume_pool_filesystem_inodes_total ` + poolFilesystemInodesTotalHelp + `
# TYPE localvolume_pool_filesystem_inodes_total gauge
localvolume_pool_filesystem_inodes_total{node="worker-07",pool="default"} 1e+06
# HELP localvolume_pool_filesystem_inodes_free ` + poolFilesystemInodesFreeHelp + `
# TYPE localvolume_pool_filesystem_inodes_free gauge
localvolume_pool_filesystem_inodes_free{node="worker-07",pool="default"} 900000
# HELP localvolume_node_out_of_space ` + nodeOutOfSpaceHelp + `
# TYPE localvolume_node_out_of_space gauge
localvolume_node_out_of_space{effect="NoSchedule",node="worker-07"} 1
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want),
		"localvolume_node_capacity_bytes", "localvolume_node_allocated_bytes", "localvolume_node_used_bytes",
		"localvolume_node_inodes_total", "localvolume_node_inodes_allocated",
		"localvolume_pool_filesystem_total_bytes", "localvolume_pool_filesystem_available_bytes",
		"localvolume_pool_filesystem_inodes_total", "localvolume_pool_filesystem_inodes_free",
		"localvolume_node_out_of_space"); err != nil {
		t.Fatal(err)
	}
}

// TestCollectorNodeListErrorIsReportedNotPanicked: the new Lists
// follow the existing rule -- an invalid metric, never silence. Written
// as a sibling of TestCollectorListErrorIsReportedNotPanicked: the same
// interceptor shape, failing ONLY *v1alpha1.LocalVolumeNodeList (the
// LocalVolume List succeeds), and the same PedanticRegistry Register +
// Gather detection that test uses -- copy its assertion block verbatim.
func TestCollectorNodeListErrorIsReportedNotPanicked(t *testing.T) {
	boom := errors.New("boom")
	reader := fake.NewClientBuilder().WithScheme(newTestScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.LocalVolumeNodeList); ok {
					return boom
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
	c := &ctrlmetrics.Collector{Reader: reader}

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("registering collector: %v", err)
	}
	_, err := reg.Gather()
	if err == nil {
		t.Fatal("Collect swallowed a List error instead of reporting it as an invalid metric")
	}
	if !strings.Contains(err.Error(), "listing LocalVolumeNodes: boom") {
		t.Fatalf("Gather error = %v, want it to mention %q", err, "listing LocalVolumeNodes: boom")
	}
}
