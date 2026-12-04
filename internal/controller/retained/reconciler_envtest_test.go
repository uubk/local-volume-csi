// SPDX-License-Identifier: Apache-2.0

package retained

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/retained/retainedtest"
)

// newReconciler hands the SAME client to both readers. APIReader is not discriminated from
// Client by this helper, a recorded and accepted gap,
// but TestReconcileMarksFromAStaleReadWithoutClobberingTheNodesWrite
// below retires it by building its own Reconciler with a staleReader as
// APIReader, so the gap no longer holds for this suite as a whole.
func newReconciler(t *testing.T) (*Reconciler, *record.FakeRecorder) {
	t.Helper()
	recorder := record.NewFakeRecorder(16)
	return &Reconciler{Client: envClient, APIReader: envClient, Recorder: recorder}, recorder
}

// createVolume creates lv with its spec, then writes lv.Status through
// the subresource (the apiserver strips status on CREATE), and registers
// a cleanup. No finalizer is ever added here -- no node agent runs -- so
// the delete completes at once.
func createVolume(t *testing.T, lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	status := lv.Status
	lv.Status = v1alpha1.LocalVolumeStatus{}
	if err := envClient.Create(envtestCtx, lv); err != nil {
		t.Fatalf("creating LocalVolume %s: %v", lv.Name, err)
	}
	t.Cleanup(func() {
		_ = envClient.Delete(context.Background(), &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: lv.Name}})
	})
	lv.Status = status
	if err := envClient.Status().Update(envtestCtx, lv); err != nil {
		t.Fatalf("writing LocalVolume %s status: %v", lv.Name, err)
	}
	return lv
}

// createPV creates pv, then writes its phase through the subresource:
// envtest runs no PV controller, so a created PV is Pending until a test
// says otherwise. The cleanup strips kubernetes.io/pv-protection first,
// because envtest also runs nothing to remove it.
func createPV(t *testing.T, pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	t.Helper()
	phase := pv.Status.Phase
	pv.Status = corev1.PersistentVolumeStatus{}
	if err := envClient.Create(envtestCtx, pv); err != nil {
		t.Fatalf("creating PersistentVolume %s: %v", pv.Name, err)
	}
	t.Cleanup(func() {
		var current corev1.PersistentVolume
		if err := envClient.Get(context.Background(), client.ObjectKey{Name: pv.Name}, &current); err != nil {
			return
		}
		current.Finalizers = nil
		_ = envClient.Update(context.Background(), &current)
		_ = envClient.Delete(context.Background(), &current)
	})
	setPVPhase(t, pv, phase)
	return pv
}

func setPVPhase(t *testing.T, pv *corev1.PersistentVolume, phase corev1.PersistentVolumePhase) {
	t.Helper()
	var current corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pv.Name}, &current); err != nil {
		t.Fatalf("reading PersistentVolume %s: %v", pv.Name, err)
	}
	current.Status.Phase = phase
	if err := envClient.Status().Update(envtestCtx, &current); err != nil {
		t.Fatalf("writing PersistentVolume %s phase %s: %v", pv.Name, phase, err)
	}
	*pv = current
}

func updatePVSpec(t *testing.T, name string, mutate func(*corev1.PersistentVolume)) {
	t.Helper()
	var current corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &current); err != nil {
		t.Fatalf("reading PersistentVolume %s: %v", name, err)
	}
	mutate(&current)
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatalf("updating PersistentVolume %s: %v", name, err)
	}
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

// statusMinusMark returns the status with the two fields this package
// owns zeroed, so two statuses can be compared on everything else.
func statusMinusMark(s v1alpha1.LocalVolumeStatus) v1alpha1.LocalVolumeStatus {
	s.RetainedAt = nil
	s.FormerClaim = nil
	return s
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

func TestReconcileMarksAReleasedRetainPV(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-mark"

	createVolume(t, retainedtest.ReadyVolume(name))
	before := getVolume(t, name)
	createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	r, recorder := newReconciler(t)

	reconcileOnce(t, r, name)

	got := getVolume(t, name)
	if got.Status.RetainedAt == nil {
		t.Fatalf("retainedAt is nil after reconciling a Released/Retain PV")
	}
	want := &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-" + name, UID: retainedtest.OriginalUID}
	if !reflect.DeepEqual(got.Status.FormerClaim, want) {
		t.Fatalf("formerClaim = %+v, want %+v", got.Status.FormerClaim, want)
	}
	// THE STATUS-UNTOUCHED PROPERTY: the merge patch must
	// carry nothing but the two fields. A full Status().Update from a
	// stale read would have zeroed usedBytes, projectID and the rest.
	if !reflect.DeepEqual(statusMinusMark(got.Status), statusMinusMark(before.Status)) {
		t.Fatalf("the mark changed status fields it does not own:\n before %+v\n after  %+v",
			statusMinusMark(before.Status), statusMinusMark(got.Status))
	}
	if got.Spec.Claim == nil || got.Spec.Claim.UID != retainedtest.OriginalUID {
		t.Fatalf("spec.claim = %+v, want untouched (uid %s); a Released PV names no bound claim", got.Spec.Claim, retainedtest.OriginalUID)
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], EventRetained) {
		t.Fatalf("events = %v, want exactly one %s", events, EventRetained)
	}
}

func TestReconcileIsIdempotentOnAMarkedVolume(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-idem"

	createVolume(t, retainedtest.ReadyVolume(name))
	createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	r, recorder := newReconciler(t)

	reconcileOnce(t, r, name)
	first := getVolume(t, name)
	reconcileOnce(t, r, name)
	second := getVolume(t, name)

	if first.ResourceVersion != second.ResourceVersion {
		t.Fatalf("resourceVersion moved %s -> %s on a second reconcile; the mark is not idempotent",
			first.ResourceVersion, second.ResourceVersion)
	}
	if !first.Status.RetainedAt.Equal(second.Status.RetainedAt) {
		t.Fatalf("retainedAt moved on a second reconcile; it is written once only")
	}
	if events := drainEvents(recorder); len(events) != 1 {
		t.Fatalf("events = %v, want exactly one across two reconciles", events)
	}
}

func TestReconcileClearsWhenThePVLeavesReleased(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-clear"

	createVolume(t, retainedtest.ReadyVolume(name))
	pv := createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	r, recorder := newReconciler(t)
	reconcileOnce(t, r, name)
	if getVolume(t, name).Status.RetainedAt == nil {
		t.Fatalf("precondition: the mark did not land")
	}
	_ = drainEvents(recorder)

	// The admin's rebind step: clear claimRef. kube-controller-manager
	// would then write Available; envtest runs no such controller, so
	// the test writes the phase it would have written.
	updatePVSpec(t, name, func(p *corev1.PersistentVolume) { p.Spec.ClaimRef = nil })
	setPVPhase(t, pv, corev1.VolumeAvailable)
	before := getVolume(t, name)

	reconcileOnce(t, r, name)

	got := getVolume(t, name)
	if got.Status.RetainedAt != nil || got.Status.FormerClaim != nil {
		t.Fatalf("mark survived the PV leaving Released: retainedAt=%v formerClaim=%+v",
			got.Status.RetainedAt, got.Status.FormerClaim)
	}
	if !reflect.DeepEqual(statusMinusMark(got.Status), statusMinusMark(before.Status)) {
		t.Fatalf("the clear changed status fields it does not own")
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], EventRebound) {
		t.Fatalf("events = %v, want exactly one %s", events, EventRebound)
	}
}

func TestReconcileRefreshesSpecClaimOnRebind(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-rebind"

	createVolume(t, retainedtest.ReadyVolume(name))
	pv := createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	r, _ := newReconciler(t)
	reconcileOnce(t, r, name)

	// The binder's work, written by the test: a new claim of the same
	// name, a fresh UID, phase Bound.
	updatePVSpec(t, name, func(p *corev1.PersistentVolume) {
		p.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: retainedtest.ClaimNS, Name: "data-" + name, UID: "uid-rebound"}
	})
	setPVPhase(t, pv, corev1.VolumeBound)
	before := getVolume(t, name)

	reconcileOnce(t, r, name)

	got := getVolume(t, name)
	if got.Status.RetainedAt != nil {
		t.Fatalf("retainedAt survived a Bound PV")
	}
	want := &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-" + name, UID: "uid-rebound"}
	if !reflect.DeepEqual(got.Spec.Claim, want) {
		t.Fatalf("spec.claim = %+v, want %+v", got.Spec.Claim, want)
	}
	if !reflect.DeepEqual(statusMinusMark(got.Status), statusMinusMark(before.Status)) {
		t.Fatalf("the refresh changed status fields it does not own")
	}
	if got.Generation == before.Generation {
		t.Fatalf("generation did not move; spec.claim was not actually patched through the main resource")
	}
}

func TestReconcileHoldsWhenThePVIsAbsent(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-absent"

	former := &v1alpha1.ClaimRef{Namespace: retainedtest.ClaimNS, Name: "data-" + name, UID: retainedtest.OriginalUID}
	createVolume(t, retainedtest.WithMark(retainedtest.ReadyVolume(name), former))
	r, recorder := newReconciler(t)

	reconcileOnce(t, r, name)

	got := getVolume(t, name)
	if got.Status.RetainedAt == nil || !reflect.DeepEqual(got.Status.FormerClaim, former) {
		t.Fatalf("an absent PV cleared the mark: retainedAt=%v formerClaim=%+v",
			got.Status.RetainedAt, got.Status.FormerClaim)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events = %v, want none on a hold", events)
	}
}

// TestReconcileStandsDownDuringAnInFlightSwap is the NON-DEGRADATION
// test, and it must be proven to fail when the stand-down is removed.
func TestReconcileStandsDownDuringAnInFlightSwap(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-midswap"

	createVolume(t, retainedtest.WithSwapInFlight(retainedtest.ReadyVolume(name)))
	createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	r, recorder := newReconciler(t)

	reconcileOnce(t, r, name)

	if got := getVolume(t, name); got.Status.RetainedAt != nil {
		t.Fatalf("a volume mid-swap was marked retained; internal/policy/swap's PreconditionFailure " +
			"would now StepWait forever")
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events = %v, want none on a stand-down", events)
	}

	// And the release: once completedAt lands, the same PV state IS
	// marked. Without this half a stand-down keyed on spec.swap's mere
	// presence would pass the assertion above.
	var lv v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &lv); err != nil {
		t.Fatal(err)
	}
	done := metav1.Now()
	lv.Spec.Swap.CompletedAt = &done
	lv.Spec.Swap.Claim = nil
	if err := envClient.Update(envtestCtx, &lv); err != nil {
		t.Fatalf("completing the swap: %v", err)
	}
	reconcileOnce(t, r, name)
	if got := getVolume(t, name); got.Status.RetainedAt == nil {
		t.Fatalf("a volume with a COMPLETED swap and a Released/Retain PV was not marked")
	}
}

// TestTheNodesStaleStatusUpdateConflictsRatherThanClobbering is the concurrency
// argument, measured: the node agent's full-object
// Status().Update from a read taken before the mark must fail with a
// Conflict, not silently drop retainedAt. And a fresh read carries the
// mark forward.
func TestTheNodesStaleStatusUpdateConflictsRatherThanClobbering(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-conflict"

	createVolume(t, retainedtest.ReadyVolume(name))
	createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	stale := getVolume(t, name) // the node's read, taken BEFORE the mark
	r, _ := newReconciler(t)
	reconcileOnce(t, r, name)

	stale.Status.UsedBytes = 8192
	err := envClient.Status().Update(envtestCtx, stale)
	if !apierrors.IsConflict(err) {
		t.Fatalf("a stale full-object status update returned %v, want a Conflict; without it the "+
			"node's write would silently drop retainedAt", err)
	}

	fresh := getVolume(t, name)
	fresh.Status.UsedBytes = 8192
	if err := envClient.Status().Update(envtestCtx, fresh); err != nil {
		t.Fatalf("a fresh full-object status update failed: %v", err)
	}
	got := getVolume(t, name)
	if got.Status.RetainedAt == nil || got.Status.UsedBytes != 8192 {
		t.Fatalf("after the node's fresh write: retainedAt=%v usedBytes=%d; want both kept",
			got.Status.RetainedAt, got.Status.UsedBytes)
	}
}

func TestReconcileMarksAForeignPVReleasedUnderDelete(t *testing.T) {
	requireEnvtest(t)
	lv := createVolume(t, retainedtest.AdoptedVolume("pvc-foreign"))
	pv := retainedtest.LegacyPV("pvc-foreign", corev1.VolumeReleased, corev1.PersistentVolumeReclaimDelete)
	pv = retainedtest.WithClaimRef(pv, retainedtest.ClaimNS, "data-pvc-foreign", retainedtest.OriginalUID)
	createPV(t, pv)

	r, recorder := newReconciler(t)
	reconcileOnce(t, r, lv.Name)

	got := getVolume(t, lv.Name)
	if got.Status.RetainedAt == nil {
		t.Fatalf("a foreign PV Released under Delete was not marked")
	}
	if got.Status.FormerClaim == nil || got.Status.FormerClaim.Name != "data-pvc-foreign" {
		t.Fatalf("formerClaim = %+v, want the PV's claimRef", got.Status.FormerClaim)
	}

	// Report the observed policy (Delete), not a promise that the PV will survive:
	// the original provisioner may still be running.
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], EventRetained) {
		t.Fatalf("events = %v, want exactly one %s", events, EventRetained)
	}
	if !strings.Contains(events[0], "reclaimPolicy Delete") {
		t.Fatalf("event = %q, want it to name reclaimPolicy Delete (the PV's actual policy)", events[0])
	}
	if strings.Contains(events[0], "reclaimPolicy Retain") {
		t.Fatalf("event = %q, wrongly names reclaimPolicy Retain for a Delete-policy PV", events[0])
	}
	if strings.Contains(events[0], "will delete") {
		t.Fatalf("event = %q, predicts what will happen to the PV instead of stating what was observed "+
			"(false during Tier 1, while upstream's provisioner is still running)", events[0])
	}
}

// staleReader serves a fixed snapshot for one LocalVolume and delegates
// everything else. It is what makes the Patch-over-Update argument
// OBSERVABLE without concurrency: a merge patch carries no resourceVersion
// and diffs only the two fields, so it merges onto whatever the node wrote
// after the snapshot; a full-object Status().Update from the same stale
// snapshot is refused with a Conflict (TestTheNodesStaleStatusUpdate...
type staleReader struct {
	client.Reader
	snapshot *v1alpha1.LocalVolume
}

func (s staleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if lv, ok := obj.(*v1alpha1.LocalVolume); ok && key.Name == s.snapshot.Name {
		s.snapshot.DeepCopyInto(lv)
		return nil
	}
	return s.Reader.Get(ctx, key, obj, opts...)
}

// TestReconcileMarksFromAStaleReadWithoutClobberingTheNodesWrite is
// The Patch-over-Update argument, made observable WITHOUT
// concurrency: Reconcile is handed a stale snapshot of the LocalVolume
// through APIReader (as if its own Get had raced a node write and lost),
// while the node's write has already landed for real, through the same
// envClient the merge patch below is issued against. A merge patch
// diffs only retainedAt/formerClaim against that stale snapshot and
// carries no resourceVersion, so it merges cleanly onto the node's write
// instead of clobbering it.
func TestReconcileMarksFromAStaleReadWithoutClobberingTheNodesWrite(t *testing.T) {
	requireEnvtest(t)
	const name = "pvc-retained-staleread"

	createVolume(t, retainedtest.ReadyVolume(name))
	createPV(t, retainedtest.WithClaimRef(retainedtest.PVIn(name, corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain),
		retainedtest.ClaimNS, "data-"+name, retainedtest.OriginalUID))
	snapshot := getVolume(t, name)

	// The node's write: a fresh read, then a full-object Status().Update
	// that moves resourceVersion -- exactly what happens between the
	// stale snapshot above and the reconcile below in the real race this
	// test replaces with a fixed ordering.
	node := getVolume(t, name)
	node.Status.UsedBytes = 8192
	if err := envClient.Status().Update(envtestCtx, node); err != nil {
		t.Fatalf("the node's status update: %v", err)
	}

	recorder := record.NewFakeRecorder(16)
	r := &Reconciler{Client: envClient, APIReader: staleReader{Reader: envClient, snapshot: snapshot}, Recorder: recorder}

	reconcileOnce(t, r, name)

	got := getVolume(t, name)
	if got.Status.RetainedAt == nil {
		t.Fatalf("retainedAt is nil after reconciling from a stale read; the node's write was clobbered")
	}
	if got.Status.UsedBytes != 8192 {
		t.Fatalf("usedBytes = %d, want 8192; the node's write did not survive the mark", got.Status.UsedBytes)
	}
}
