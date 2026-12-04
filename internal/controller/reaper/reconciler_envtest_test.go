// SPDX-License-Identifier: Apache-2.0

package reaper

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/reaper"
	"github.com/uubk/local-volume-csi/internal/policy/reaper/reapertest"
)

// newReconciler hands the SAME client to both readers, with a fixed
// clock. Tests that need the
// destructive step to see a different Node list than the decision did
// build their own Reconciler with a nodeInjector as APIReader.
func newReconciler(t *testing.T, now time.Time) (*Reconciler, *record.FakeRecorder) {
	t.Helper()
	recorder := record.NewFakeRecorder(16)
	return &Reconciler{Client: envClient, APIReader: envClient, Recorder: recorder, Now: func() time.Time { return now }}, recorder
}

// createVolume creates lv with its spec AND its metadata.finalizers, then
// writes lv.Status through the subresource, and registers a cleanup
// that strips finalizers before deleting -- no node agent runs here, so
// nothing else ever would.
func createVolume(t *testing.T, lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	status := lv.Status
	lv.Status = v1alpha1.LocalVolumeStatus{}
	if err := envClient.Create(envtestCtx, lv); err != nil {
		t.Fatalf("creating LocalVolume %s: %v", lv.Name, err)
	}
	t.Cleanup(func() {
		var current v1alpha1.LocalVolume
		if err := envClient.Get(context.Background(), client.ObjectKey{Name: lv.Name}, &current); err != nil {
			return
		}
		current.Finalizers = nil
		_ = envClient.Update(context.Background(), &current)
		_ = envClient.Delete(context.Background(), &current)
	})
	lv.Status = status
	if err := envClient.Status().Update(envtestCtx, lv); err != nil {
		t.Fatalf("writing LocalVolume %s status: %v", lv.Name, err)
	}
	return lv
}

// createPool creates the named pool with the given policy and grace and
// registers a cleanup. Pools are cluster-scoped and every test uses a
// distinct name, so cases stay isolated.
func createPool(t *testing.T, name string, orphanPolicy v1alpha1.OrphanPolicy, grace *time.Duration) *v1alpha1.LocalVolumePool {
	t.Helper()
	pool := reapertest.TestPool(orphanPolicy, grace)
	pool.Name = name
	if err := envClient.Create(envtestCtx, pool); err != nil {
		t.Fatalf("creating LocalVolumePool %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), pool) })
	return pool
}

// createNode creates a Node carrying value under the pool's identity key
// (reapertest.TestIdentityKey) and registers a cleanup.
func createNode(t *testing.T, name, value string) *corev1.Node {
	t.Helper()
	node := reapertest.NodeCarrying(name, value)
	if err := envClient.Create(envtestCtx, &node); err != nil {
		t.Fatalf("creating Node %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), &node) })
	return &node
}

// volumeIn is reapertest.OrphanVolume retargeted at the named pool, so each test's
// pool and volume agree.
func volumeIn(name, poolName string) *v1alpha1.LocalVolume {
	lv := reapertest.OrphanVolume(name)
	lv.Spec.PoolName = poolName
	return lv
}

func reconcileOnce(t *testing.T, r *Reconciler, name string) reconcile.Result {
	t.Helper()
	result, err := r.Reconcile(envtestCtx, reconcile.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		t.Fatalf("reconciling %s: %v", name, err)
	}
	return result
}

func getVolume(t *testing.T, name string) *v1alpha1.LocalVolume {
	t.Helper()
	var lv v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &lv); err != nil {
		t.Fatalf("reading LocalVolume %s: %v", name, err)
	}
	return &lv
}

func requestDeletion(t *testing.T, name string) {
	t.Helper()
	if err := envClient.Delete(envtestCtx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatalf("deleting LocalVolume %s: %v", name, err)
	}
	if lv := getVolume(t, name); lv.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(lv, policy.FinalizerNodeCleanup) {
		t.Fatalf("precondition: %s should be terminating behind its finalizer; finalizers=%v", name, lv.Finalizers)
	}
}

// statusMinusMark returns the status with the three fields this package
// writes zeroed, so two statuses can be compared on everything else.
func statusMinusMark(s v1alpha1.LocalVolumeStatus) v1alpha1.LocalVolumeStatus {
	s.OrphanedAt = nil
	s.Phase = ""
	s.Conditions = nil
	return s
}

func readyCondition(t *testing.T, lv *v1alpha1.LocalVolume) metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(lv.Status.Conditions, policy.ConditionReady)
	if c == nil {
		t.Fatalf("%s has no Ready condition: %+v", lv.Name, lv.Status.Conditions)
	}
	return *c
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func requireEvent(t *testing.T, events []string, kind, reason string) {
	t.Helper()
	for _, e := range events {
		if strings.HasPrefix(e, kind+" "+reason+" ") {
			return
		}
	}
	t.Fatalf("no %s %s event among %v", kind, reason, events)
}

func TestReconcileMarksAVolumeWhoseIdentityNoNodeCarries(t *testing.T) {
	requireEnvtest(t)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	pool := createPool(t, "pool-mark", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, volumeIn("pvc-mark", pool.Name))
	before := getVolume(t, lv.Name)

	r, recorder := newReconciler(t, now)
	result := reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseOrphaned {
		t.Fatalf("phase = %q, want Orphaned (the controller writes it here)", got.Status.Phase)
	}
	if got.Status.OrphanedAt == nil || !got.Status.OrphanedAt.Time.Equal(now) {
		t.Fatalf("orphanedAt = %v, want the reconciler's clock %v", got.Status.OrphanedAt, now)
	}
	c := readyCondition(t, got)
	if c.Status != metav1.ConditionFalse || c.Reason != policy.ReasonOrphaned {
		t.Fatalf("Ready = %s/%s, want False/%s", c.Status, c.Reason, policy.ReasonOrphaned)
	}
	if !strings.Contains(c.Message, reapertest.TestIdentityKey+"="+reapertest.TestNodeID) {
		t.Fatalf("condition message %q does not name the missing identity", c.Message)
	}
	if !reflect.DeepEqual(statusMinusMark(before.Status), statusMinusMark(got.Status)) {
		t.Fatalf("the mark disturbed a node-written field:\nbefore %+v\nafter  %+v",
			statusMinusMark(before.Status), statusMinusMark(got.Status))
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0 under Retain (the only timer is a pending Delete release)", result.RequeueAfter)
	}
	requireEvent(t, drainEvents(recorder), corev1.EventTypeWarning, EventOrphaned)
}

func TestReconcileIsIdempotentOnAMarkedVolume(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-idem", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, volumeIn("pvc-idem", pool.Name))
	r, recorder := newReconciler(t, now)
	reconcileOnce(t, r, lv.Name)
	drainEvents(recorder)
	before := getVolume(t, lv.Name)

	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("resourceVersion changed (%s -> %s) on a second pass; a marked, consistent volume must see NO write",
			before.ResourceVersion, got.ResourceVersion)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("a second pass emitted %v; the Orphaned event fires once", events)
	}
}

func TestReconcileClearsWhenANodeCarriesTheIdentityAgain(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-clear", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, volumeIn("pvc-clear", pool.Name))
	r, recorder := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	drainEvents(recorder)

	createNode(t, "node-clear", reapertest.TestNodeID)
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.Status.OrphanedAt != nil {
		t.Fatalf("orphanedAt still set after a Node returned")
	}
	if got.Status.Phase != v1alpha1.VolumePhaseOrphaned {
		t.Fatalf("phase = %q, want Orphaned LEFT IN PLACE for the agent to re-derive", got.Status.Phase)
	}
	if c := readyCondition(t, got); c.Status != metav1.ConditionFalse || c.Reason != policy.ReasonPending {
		t.Fatalf("Ready = %s/%s, want False/%s", c.Status, c.Reason, policy.ReasonPending)
	}
	requireEvent(t, drainEvents(recorder), corev1.EventTypeNormal, EventNodeReturned)
}

// TestReconcileClearLeavesAnAgentsFreshPhaseAlone: the agent got there
// first -- it re-derived Ready and Provisioned/True, carrying orphanedAt
// forward -- and the clear must null the field WITHOUT touching the phase
// or overwriting the agent's fresher condition.
func TestReconcileClearLeavesAnAgentsFreshPhaseAlone(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-fresh-phase", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, volumeIn("pvc-fresh-phase", pool.Name))
	r, recorder := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	drainEvents(recorder)

	agentView := getVolume(t, lv.Name)
	agentView.Status.Phase = v1alpha1.VolumePhaseReady
	meta.SetStatusCondition(&agentView.Status.Conditions, metav1.Condition{
		Type: policy.ConditionReady, Status: metav1.ConditionTrue, Reason: "Provisioned", Message: "ok",
	})
	if err := envClient.Status().Update(envtestCtx, agentView); err != nil {
		t.Fatalf("simulating the agent's write: %v", err)
	}

	createNode(t, "node-fresh-phase", reapertest.TestNodeID)
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.Status.OrphanedAt != nil {
		t.Fatalf("orphanedAt still set")
	}
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want the agent's Ready untouched", got.Status.Phase)
	}
	if c := readyCondition(t, got); c.Reason != "Provisioned" || c.Status != metav1.ConditionTrue {
		t.Fatalf("Ready = %s/%s, want the agent's Provisioned/True untouched", c.Status, c.Reason)
	}
}

// TestReconcileReassertsThePhaseAnAgentOverwrote is the one-pass
// race: the Node object is gone, the mark is written, and an agent
// rewrites Ready with a full-object status update (carrying orphanedAt
// forward, as the real agent does). The next pass must put Orphaned
// back WITHOUT restamping orphanedAt and WITHOUT a second event.
func TestReconcileReassertsThePhaseAnAgentOverwrote(t *testing.T) {
	requireEnvtest(t)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	pool := createPool(t, "pool-reassert", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, volumeIn("pvc-reassert", pool.Name))
	r, recorder := newReconciler(t, now)
	reconcileOnce(t, r, lv.Name)
	drainEvents(recorder)

	// The agent's write: whole status, phase Ready, orphanedAt carried.
	agentView := getVolume(t, lv.Name)
	agentView.Status.Phase = v1alpha1.VolumePhaseReady
	meta.SetStatusCondition(&agentView.Status.Conditions, metav1.Condition{
		Type: policy.ConditionReady, Status: metav1.ConditionTrue, Reason: "Provisioned", Message: "ok",
	})
	if err := envClient.Status().Update(envtestCtx, agentView); err != nil {
		t.Fatalf("simulating the agent's write: %v", err)
	}

	r.Now = func() time.Time { return now.Add(10 * time.Minute) }
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseOrphaned {
		t.Fatalf("phase = %q, want Orphaned re-asserted", got.Status.Phase)
	}
	if !got.Status.OrphanedAt.Time.Equal(now) {
		t.Fatalf("orphanedAt = %v, want the ORIGINAL %v -- the grace is counted from the first mark", got.Status.OrphanedAt, now)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("re-assert emitted %v; the event fires only on the first observation", events)
	}
}

func TestReconcileHoldsUnderRetainPastTheGrace(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-retain", v1alpha1.OrphanRetain, reapertest.Duration(0))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-retain", pool.Name), now.Add(-2*time.Hour)))
	requestDeletion(t, lv.Name)
	before := getVolume(t, lv.Name)

	r, recorder := newReconciler(t, now)
	result := reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) {
		t.Fatalf("the finalizer was removed under Retain, which never acts")
	}
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("resourceVersion changed under Retain; nothing should be written")
	}
	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v under Retain; there is nothing to wait for", result.RequeueAfter)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events under Retain: %v", events)
	}
}

func TestReconcileReleasesARequestedDeletionUnderDeleteAfterTheGrace(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-release", v1alpha1.OrphanDelete, reapertest.Duration(time.Hour))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-release", pool.Name), now.Add(-2*time.Hour)))
	requestDeletion(t, lv.Name)

	r, recorder := newReconciler(t, now)
	reconcileOnce(t, r, lv.Name)

	var gone v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: lv.Name}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("the record still exists (finalizers %v, err %v); the requested deletion was not unblocked", gone.Finalizers, err)
	}
	requireEvent(t, drainEvents(recorder), corev1.EventTypeWarning, EventOrphanReleased)
}

func TestReconcileWaitsOutTheGraceWithARequeue(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-wait", v1alpha1.OrphanDelete, reapertest.Duration(time.Hour))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-wait", pool.Name), now.Add(-30*time.Minute)))
	requestDeletion(t, lv.Name)

	r, _ := newReconciler(t, now)
	result := reconcileOnce(t, r, lv.Name)

	if got := getVolume(t, lv.Name); !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) {
		t.Fatalf("released before the grace elapsed")
	}
	// reapertest.WithOrphanMark truncates to the second, so allow that much slack.
	if result.RequeueAfter < 29*time.Minute || result.RequeueAfter > 31*time.Minute {
		t.Fatalf("RequeueAfter = %v, want ~30m -- the expiry is the one event nothing emits", result.RequeueAfter)
	}
}

func TestReconcileDoesNotReleaseWithoutADeletionRequest(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-noreq", v1alpha1.OrphanDelete, reapertest.Duration(0))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-noreq", pool.Name), now.Add(-2*time.Hour)))
	before := getVolume(t, lv.Name)

	r, _ := newReconciler(t, now)
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) || got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("the reaper acted on a volume nobody is deleting (finalizers %v, rv %s -> %s)",
			got.Finalizers, before.ResourceVersion, got.ResourceVersion)
	}
}

func TestReconcileWritesReleasedAtOnACleanupRecordAndKeepsItsFinalizer(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-gc", v1alpha1.OrphanDelete, reapertest.Duration(0))
	rec := reapertest.CleanupRecord("pvc-gc")
	rec.Spec.PoolName = pool.Name
	rec.DeletionTimestamp = nil // the apiserver sets it; requestDeletion below
	rec = createVolume(t, reapertest.WithOrphanMark(rec, now.Add(-time.Hour)))
	requestDeletion(t, rec.Name)

	r, recorder := newReconciler(t, now)
	reconcileOnce(t, r, rec.Name)

	got := getVolume(t, rec.Name)
	if got.Status.ReleasedAt == nil {
		t.Fatalf("releasedAt unset; legacy GC has nothing to finish on")
	}
	if !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) {
		t.Fatalf("the reaper removed a CLEANUP record's finalizer; GC would then refuse RecordVanished and strand the PV")
	}
	if c := readyCondition(t, got); c.Reason != policy.ReasonOrphaned {
		t.Fatalf("Ready reason = %s, want %s (the reaper, not the node, declared it gone)", c.Reason, policy.ReasonOrphaned)
	}
	requireEvent(t, drainEvents(recorder), corev1.EventTypeWarning, EventOrphanReleased)

	before := getVolume(t, rec.Name)
	reconcileOnce(t, r, rec.Name)
	if got := getVolume(t, rec.Name); got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("a released cleanup record was written again")
	}
}

// nodeInjector is an APIReader whose Node List returns one Node MORE
// than the apiserver holds: it models a Node that registered between
// the reconciler's cached decision and its uncached re-read.
// On a quiet envtest the two reads agree, so without injection the
// re-read is unobservable.
type nodeInjector struct {
	client.Reader
	node corev1.Node
}

func (n nodeInjector) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := n.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	if nodes, ok := list.(*corev1.NodeList); ok {
		nodes.Items = append(nodes.Items, n.node)
	}
	return nil
}

func TestReconcileAbortsTheReleaseWhenAFreshReadFindsANode(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-fresh", v1alpha1.OrphanDelete, reapertest.Duration(0))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-fresh", pool.Name), now.Add(-time.Hour)))
	requestDeletion(t, lv.Name)

	recorder := record.NewFakeRecorder(16)
	r := &Reconciler{
		Client:    envClient, // cached view: no Node
		APIReader: nodeInjector{Reader: envClient, node: reapertest.NodeCarrying("node-fresh", reapertest.TestNodeID)},
		Recorder:  recorder,
		Now:       func() time.Time { return now },
	}
	// The decision reads the LocalVolume through APIReader too; the
	// injector only touches NodeList, so that read is unaffected.
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) {
		t.Fatalf("released on the cached decision alone; the uncached re-read found a Node")
	}
	for _, e := range drainEvents(recorder) {
		if strings.Contains(e, EventOrphanReleased) {
			t.Fatalf("OrphanReleased evented on an aborted release: %s", e)
		}
	}
}

func TestReconcileStandsDownWhenThePoolIsMissing(t *testing.T) {
	requireEnvtest(t)
	lv := createVolume(t, volumeIn("pvc-nopool", "pool-that-does-not-exist"))
	before := getVolume(t, lv.Name)
	r, recorder := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	got := getVolume(t, lv.Name)
	if got.ResourceVersion != before.ResourceVersion || got.Status.OrphanedAt != nil {
		t.Fatalf("wrote to a volume whose pool does not exist; the reaper must stand down")
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events on a stand-down: %v", events)
	}
}

func TestReconcileDoesNotMarkWhenTwoNodesCarryTheIdentity(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-split", v1alpha1.OrphanRetain, nil)
	createNode(t, "node-split-a", "split-"+reapertest.TestNodeID)
	createNode(t, "node-split-b", "split-"+reapertest.TestNodeID)
	lv := volumeIn("pvc-split", pool.Name)
	lv.Spec.NodeID = "split-" + reapertest.TestNodeID
	lv = createVolume(t, lv)
	before := getVolume(t, lv.Name)
	r, _ := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	if got := getVolume(t, lv.Name); got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("marked a volume whose identity two Nodes carry -- a split brain, not an orphan")
	}
}

// TestReconcileMarksWhenTheValueIsCarriedUnderTheWRONGKey pins the KEY
// half of the reconciler's read through the real apiserver. The Node
// this test creates is NAMED after the identity value, so its
// kubernetes.io/hostname label equals spec.nodeID -- and it carries
// nothing under the pool's example.com/rack-slot.
func TestReconcileMarksWhenTheValueIsCarriedUnderTheWRONGKey(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-wrong-key", v1alpha1.OrphanRetain, nil)
	createNode(t, reapertest.TestNodeID, "")
	lv := createVolume(t, volumeIn("pvc-wrong-key", pool.Name))
	r, _ := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	got := getVolume(t, lv.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseOrphaned || got.Status.OrphanedAt == nil {
		t.Fatalf("phase = %q orphanedAt = %v; a Node carrying the VALUE under kubernetes.io/hostname "+
			"while the pool's key is %s presents nothing", got.Status.Phase, got.Status.OrphanedAt, reapertest.TestIdentityKey)
	}
}

func TestReconcileMarksAFailedVolume(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-failed", v1alpha1.OrphanRetain, nil)
	lv := createVolume(t, reapertest.WithPhase(volumeIn("pvc-failed", pool.Name), v1alpha1.VolumePhaseFailed))
	r, _ := newReconciler(t, time.Now())
	reconcileOnce(t, r, lv.Name)
	if got := getVolume(t, lv.Name); got.Status.Phase != v1alpha1.VolumePhaseOrphaned {
		t.Fatalf("phase = %q, want Orphaned over Failed", got.Status.Phase)
	}
}

// startManager runs a real manager with the reaper registered, for the
// two watch tests below: SkipNameValidation because
// controller names are process-global and `go test -count=2` reruns
// this in one process; BindAddress "0" so no port collides.
func startManager(t *testing.T, now func() time.Time) *Reconciler {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:         envScheme,
		LeaderElection: false,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Controller:     config.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}
	r := &Reconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorderFor("reaper-test"),
		Now:       now,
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
	return r
}

func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestTheNodeWatchMarksAndClearsWithoutAResync is the Node watch
// as a non-degradation test: the manager's SyncPeriod is the default ten
// hours, so only a watch event can drive either transition inside the
// 20s window.
func TestTheNodeWatchMarksAndClearsWithoutAResync(t *testing.T) {
	requireEnvtest(t)
	pool := createPool(t, "pool-nodewatch", v1alpha1.OrphanRetain, nil)
	node := createNode(t, "node-watch", "watch-"+reapertest.TestNodeID)
	startManager(t, time.Now)

	lv := volumeIn("pvc-nodewatch", pool.Name)
	lv.Spec.NodeID = "watch-" + reapertest.TestNodeID
	lv = createVolume(t, lv)
	// Healthy: the For(LocalVolume) event reconciles it to Hold.
	time.Sleep(time.Second)
	if got := getVolume(t, lv.Name); got.Status.OrphanedAt != nil {
		t.Fatalf("marked while its Node exists")
	}

	if err := envClient.Delete(envtestCtx, node); err != nil {
		t.Fatalf("deleting the Node: %v", err)
	}
	waitFor(t, "the Node DELETE event to mark the volume", func() bool {
		return getVolume(t, lv.Name).Status.OrphanedAt != nil
	})

	createNode(t, "node-watch-2", "watch-"+reapertest.TestNodeID)
	waitFor(t, "the Node CREATE event to clear the mark", func() bool {
		got := getVolume(t, lv.Name)
		return got.Status.OrphanedAt == nil && got.Status.Phase == v1alpha1.VolumePhaseOrphaned
	})
}

// Changing only the pool policy must wake the reconciler for an already marked record.
func TestThePoolWatchReleasesALongMarkedRecordOnAPolicyFlip(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	pool := createPool(t, "pool-flip", v1alpha1.OrphanRetain, reapertest.Duration(0))
	lv := createVolume(t, reapertest.WithOrphanMark(volumeIn("pvc-flip", pool.Name), now.Add(-2*time.Hour)))
	requestDeletion(t, lv.Name)
	startManager(t, time.Now)
	time.Sleep(time.Second)
	if got := getVolume(t, lv.Name); !controllerutil.ContainsFinalizer(got, policy.FinalizerNodeCleanup) {
		t.Fatalf("released under Retain")
	}

	var current v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.OrphanPolicy = v1alpha1.OrphanDelete
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatalf("flipping the pool to Delete: %v", err)
	}
	waitFor(t, "the pool UPDATE event to release the record", func() bool {
		var gone v1alpha1.LocalVolume
		return apierrors.IsNotFound(envClient.Get(envtestCtx, client.ObjectKey{Name: lv.Name}, &gone))
	})
}
