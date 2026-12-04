// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/exhaustion"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

func hasReason(events []corev1.Event, eventType, reason string) *corev1.Event {
	for i := range events {
		if events[i].Type == eventType && events[i].Reason == reason {
			return &events[i]
		}
	}
	return nil
}

// Even without a PVC object, the PV's claimRef supplies the event namespace,
// name and UID. The event is mirrored on the LocalVolume.
func TestVolumeNearFullLandsInTheClaimsNamespaceWithNoPVCObject(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-ev-vol", "ev-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-vol", noSchedule(95, 85, 300))
	id := "ev-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 40))

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-ev"}}
	if err := envClient.Create(envtestCtx, ns); err != nil && !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	lv := exhaustiontest.ReadyVolume("pvc-ev-vol", pool.Name, 10<<30, 96<<30/10) // 95% (percentOf rounds down: 95.999...% -> 95)
	lv.Spec.NodeID = id
	lv.Spec.Claim = &v1alpha1.ClaimRef{Namespace: "tenant-ev", Name: "data", UID: "11111111-1111-1111-1111-111111111111"}
	lv = createEnvVolume(t, lv)
	createEnvPV(t, lv.Name, corev1.PersistentVolumeReclaimDelete, lv.Spec.Claim)

	r := &Reconciler{Client: envClient, APIReader: envClient, Recorder: realRecorder(t), Now: time.Now}
	reconcileNode(t, r, node.Name)

	events := eventsOn(t, "tenant-ev", "PersistentVolumeClaim", "data", func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeWarning, policy.EventVolumeNearFull) != nil
	})
	e := hasReason(events, corev1.EventTypeWarning, policy.EventVolumeNearFull)
	if e == nil {
		t.Fatalf("no Warning/VolumeNearFull on tenant-ev/data; events: %+v", events)
	}
	if string(e.InvolvedObject.UID) != lv.Spec.Claim.UID || e.InvolvedObject.Namespace != "tenant-ev" {
		t.Errorf("involvedObject = %+v, want the claim's namespace and UID from the PV's claimRef", e.InvolvedObject)
	}
	if !strings.Contains(e.Message, "95%") || !strings.Contains(e.Message, "threshold 95") || !strings.Contains(e.Message, "quotaMode Enforce") {
		t.Errorf("message = %q, want the percent, the held threshold and the mode", e.Message)
	}
	mirror := eventsOn(t, "", "LocalVolume", lv.Name, func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeWarning, policy.EventVolumeNearFull) != nil
	})
	if hasReason(mirror, corev1.EventTypeWarning, policy.EventVolumeNearFull) == nil {
		t.Errorf("not mirrored on the LocalVolume; events: %+v", mirror)
	}

	// Full, then recovered.
	lv.Status.UsedBytes = 10 << 30
	if err := envClient.Status().Update(envtestCtx, lv); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	events = eventsOn(t, "tenant-ev", "PersistentVolumeClaim", "data", func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeWarning, policy.EventVolumeFull) != nil
	})
	if hasReason(events, corev1.EventTypeWarning, policy.EventVolumeFull) == nil {
		t.Fatalf("no Warning/VolumeFull on tenant-ev/data at 100%%; events: %+v", events)
	}
	lv.Status.UsedBytes = 1 << 30
	if err := envClient.Status().Update(envtestCtx, lv); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	events = eventsOn(t, "tenant-ev", "PersistentVolumeClaim", "data", func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeNormal, policy.EventVolumeUsageRecovered) != nil
	})
	if hasReason(events, corev1.EventTypeNormal, policy.EventVolumeUsageRecovered) == nil {
		t.Errorf("no Normal/VolumeUsageRecovered after draining; events: %+v", events)
	}
}

func TestNoVolumeEventForAStampingVolumeOrAnUnboundPV(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-ev-skip", "es-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-skip", noSchedule(95, 85, 300))
	id := "es-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 40))

	stamping := exhaustiontest.WithPhase(exhaustiontest.ReadyVolume("pvc-ev-stamping", pool.Name, 10<<30, 10<<30), v1alpha1.VolumePhaseStamping)
	stamping.Spec.NodeID = id
	stamping = createEnvVolume(t, stamping)
	createEnvPV(t, stamping.Name, corev1.PersistentVolumeReclaimDelete, stamping.Spec.Claim)

	unbound := exhaustiontest.ReadyVolume("pvc-ev-unbound", pool.Name, 10<<30, 10<<30)
	unbound.Spec.NodeID = id
	unbound = createEnvVolume(t, unbound)
	createEnvPV(t, unbound.Name, corev1.PersistentVolumeReclaimDelete, nil)

	r, recorder := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	if recorded(recorder, "Warning "+policy.EventVolumeFull) || recorded(recorder, "Warning "+policy.EventVolumeNearFull) {
		t.Fatal("a volume event for a Stamping volume or a PV with no claim UID")
	}
}

// TestNoVolumeEventForARetainedVolumeLaggingPhaseReady is the per-volume event's
// "Retained... get no volume event", measured across the lag window
// the architecture describes ("the phase
// follows them"): the node agent has not yet rewritten phase Retained
// in place of Ready -- one node reconcile behind, or a whole node
// outage -- so the volume's status can read Phase Ready with
// RetainedAt already set.
func TestNoVolumeEventForARetainedVolumeLaggingPhaseReady(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-ev-lag", "lg-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-lag", noSchedule(95, 85, 300))
	id := "lg-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 40))

	lv := exhaustiontest.ReadyVolume("pvc-ev-lag", pool.Name, 10<<30, 96<<30/10) // 95%, phase still Ready
	lv.Spec.NodeID = id
	retainedAt := metav1.Now()
	lv.Status.RetainedAt = &retainedAt
	lv.Status.FormerClaim = lv.Spec.Claim
	lv = createEnvVolume(t, lv)
	createEnvPV(t, lv.Name, corev1.PersistentVolumeReclaimRetain, lv.Spec.Claim)

	r, recorder := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	if recorded(recorder, "Warning "+policy.EventVolumeNearFull) {
		t.Fatal("VolumeNearFull for a volume with RetainedAt set, even though Phase still reads Ready " +
			"(the node agent has not caught up yet) -- the gate must read RetainedAt, not just Phase")
	}
}

// TestPoolNearFullAndTaintedEventsCarryTheReport is the top-consumers report end to
// end on a real apiserver: retained first, the former claim, reclaim
// Retain named with its consequence, Adopted marked, the retained
// total, the Succeeded pod's hint and NOT the Running pod's; on the Node
// and mirrored on the LocalVolumeNode.
func TestPoolNearFullAndTaintedEventsCarryTheReport(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-ev-pool", "ep-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-pool", noSchedule(95, 85, 300))
	id := "ep-" + exhaustiontest.TestNodeID

	retained := exhaustiontest.WithRetained(exhaustiontest.ReadyVolume("pvc-ep-retained", pool.Name, 300<<20, 300<<20))
	retained.Spec.NodeID = id
	retained = createEnvVolume(t, retained)
	createEnvPV(t, retained.Name, corev1.PersistentVolumeReclaimRetain, nil)

	adopted := exhaustiontest.WithProvenance(exhaustiontest.ReadyVolume("pvc-ep-adopted", pool.Name, 200<<20, 200<<20), v1alpha1.ProvenanceAdopted)
	adopted.Spec.NodeID = id
	adopted = createEnvVolume(t, adopted)
	createEnvPV(t, adopted.Name, corev1.PersistentVolumeReclaimRetain, adopted.Spec.Claim)

	big := exhaustiontest.ReadyVolume("pvc-ep-big", pool.Name, 400<<20, 400<<20)
	big.Spec.NodeID = id
	big = createEnvVolume(t, big)
	createEnvPV(t, big.Name, corev1.PersistentVolumeReclaimDelete, big.Spec.Claim)

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
	if err := envClient.Create(envtestCtx, ns); err != nil && !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	pod := func(name string, phase corev1.PodPhase, claim string) {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
			Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "c", Image: "busybox"}},
				Volumes: []corev1.Volume{{Name: "d", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}}}
		if err := envClient.Create(envtestCtx, p); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = envClient.Delete(envtestCtx, p) })
		p.Status.Phase = phase
		if err := envClient.Status().Update(envtestCtx, p); err != nil {
			t.Fatal(err)
		}
	}
	pod("job-done", corev1.PodSucceeded, big.Spec.Claim.Name)
	pod("live", corev1.PodRunning, big.Spec.Claim.Name)

	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 97))
	r := &Reconciler{Client: envClient, APIReader: envClient, Recorder: realRecorder(t), Now: time.Now}
	reconcileNode(t, r, node.Name)

	events := eventsOn(t, "", "Node", node.Name, func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeWarning, policy.EventPoolNearFull) != nil &&
			hasReason(es, corev1.EventTypeWarning, policy.EventOutOfSpaceTainted) != nil
	})
	for _, reason := range []string{policy.EventPoolNearFull, policy.EventOutOfSpaceTainted} {
		e := hasReason(events, corev1.EventTypeWarning, reason)
		if e == nil {
			t.Fatalf("no Warning/%s on the Node; events: %+v", reason, events)
		}
		msg := e.Message
		for _, want := range []string{
			"pvc-ep-retained 300Mi (RETAINED, formerClaim team-a/data-pvc-ep-retained, reclaimPolicy Retain",
			"pvc-ep-big 400Mi (claim team-a/data-pvc-ep-big, reclaimPolicy Delete)",
			"pvc-ep-adopted 200Mi (claim team-a/data-pvc-ep-adopted, reclaimPolicy Retain, ADOPTED",
			"pod team-a/job-done (Succeeded) still references claim team-a/data-pvc-ep-big",
			"300Mi held by 1 retained volume",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s message lacks %q:\n%s", reason, want, msg)
			}
		}
		if strings.Contains(msg, "team-a/live") {
			t.Errorf("%s message names the Running pod:\n%s", reason, msg)
		}
		if idx := strings.Index(msg, "pvc-ep-retained"); idx < 0 || idx > strings.Index(msg, "pvc-ep-big") {
			t.Errorf("%s: the retained volume is not listed FIRST:\n%s", reason, msg)
		}
	}
	mirror := eventsOn(t, "", "LocalVolumeNode", node.Name, func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeWarning, policy.EventPoolNearFull) != nil
	})
	if hasReason(mirror, corev1.EventTypeWarning, policy.EventPoolNearFull) == nil {
		t.Errorf("PoolNearFull not mirrored on the LocalVolumeNode; events: %+v", mirror)
	}
}

// TestAHeldLevelIsReemittedAfterThirtyMinutes: the clock moved 31
// minutes, the same status published again, the PoolNearFull event's
// count reaches 2 (client-go's correlator aggregates an identical event
// into one object with a count).
func TestAHeldLevelIsReemittedAfterThirtyMinutes(t *testing.T) {
	requireEnvtest(t)
	t0 := time.Now()
	node := createEnvNode(t, "node-ev-reemit", "er-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-reemit", noSchedule(95, 85, 300))
	id := "er-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 80)) // level 75 held, no taint
	r := &Reconciler{Client: envClient, APIReader: envClient, Recorder: realRecorder(t), Now: func() time.Time { return t0 }}
	reconcileNode(t, r, node.Name)
	r.Now = func() time.Time { return t0.Add(29 * time.Minute) }
	reconcileNode(t, r, node.Name)
	r.Now = func() time.Time { return t0.Add(31 * time.Minute) }
	reconcileNode(t, r, node.Name)
	events := eventsOn(t, "", "Node", node.Name, func(es []corev1.Event) bool {
		e := hasReason(es, corev1.EventTypeWarning, policy.EventPoolNearFull)
		return e != nil && (e.Count >= 2 || len(es) >= 2)
	})
	e := hasReason(events, corev1.EventTypeWarning, policy.EventPoolNearFull)
	if e == nil || (e.Count < 2 && countReason(events, policy.EventPoolNearFull) < 2) {
		t.Fatalf("PoolNearFull emitted once over 31 minutes (count=%d, events=%d); want a re-emit", eventCount(e), countReason(events, policy.EventPoolNearFull))
	}
}

func countReason(events []corev1.Event, reason string) int {
	n := 0
	for i := range events {
		if events[i].Reason == reason {
			n++
		}
	}
	return n
}

func eventCount(e *corev1.Event) int32 {
	if e == nil {
		return 0
	}
	return e.Count
}

// TestPoolRecoveryEmitsNormal: the level falls, the Normal recovery
// lands on the Node.
func TestPoolRecoveryEmitsNormal(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-ev-recover", "rc-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-ev-recover", noSchedule(95, 85, 300))
	id := "rc-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 91))
	r := &Reconciler{Client: envClient, APIReader: envClient, Recorder: realRecorder(t), Now: time.Now}
	reconcileNode(t, r, node.Name)
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 30))
	reconcileNode(t, r, node.Name)
	events := eventsOn(t, "", "Node", node.Name, func(es []corev1.Event) bool {
		return hasReason(es, corev1.EventTypeNormal, policy.EventPoolUsageRecovered) != nil
	})
	e := hasReason(events, corev1.EventTypeNormal, policy.EventPoolUsageRecovered)
	if e == nil || !strings.Contains(e.Message, "below the 90% threshold it held") {
		t.Fatalf("recovery = %+v, want Normal/PoolUsageRecovered naming the 90 level it held; events: %+v", e, events)
	}
}
