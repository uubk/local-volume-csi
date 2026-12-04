// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// settledVolume is a provisioned volume nothing is outstanding on.
func settledVolume() *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-events", UID: "uid-1", ResourceVersion: "1", Generation: 1,
			Finalizers: []string{FinalizerNodeCleanup},
		},
		Spec:   v1alpha1.LocalVolumeSpec{NodeID: "worker-07"},
		Status: v1alpha1.LocalVolumeStatus{Phase: v1alpha1.VolumePhaseReady, ProjectID: 1000},
	}
}

func TestVolumeNeedsPass(t *testing.T) {
	now := metav1.Now()
	setLabel := func(key, value string) func(*v1alpha1.LocalVolume) {
		return func(v *v1alpha1.LocalVolume) { v.Labels = map[string]string{key: value} }
	}
	both := func(mutations ...func(*v1alpha1.LocalVolume)) func(*v1alpha1.LocalVolume) {
		return func(v *v1alpha1.LocalVolume) {
			for _, mutate := range mutations {
				mutate(v)
			}
		}
	}
	phase := func(p v1alpha1.VolumePhase) func(*v1alpha1.LocalVolume) {
		return func(v *v1alpha1.LocalVolume) { v.Status.Phase = p }
	}
	unchanged := func(*v1alpha1.LocalVolume) {}

	for _, tc := range []struct {
		name          string
		before, after func(*v1alpha1.LocalVolume)
		want          bool
	}{
		// What this agent writes itself.
		{name: "own: usage", before: unchanged, after: func(v *v1alpha1.LocalVolume) {
			v.Status.UsedBytes, v.Status.InodesUsed = 4096, 2
		}},
		{name: "own: finalizer added", before: func(v *v1alpha1.LocalVolume) { v.Finalizers = nil }, after: unchanged},
		{name: "own: project ID allocated", before: func(v *v1alpha1.LocalVolume) { v.Status = v1alpha1.LocalVolumeStatus{} },
			after: phase(v1alpha1.VolumePhasePending)},
		{name: "own: walk progress", before: phase(v1alpha1.VolumePhaseStamping), after: func(v *v1alpha1.LocalVolume) {
			v.Status.Phase = v1alpha1.VolumePhaseStamping
			v.Status.StampCursor, v.Status.VisitedInodes = "a/b", 3
		}},
		{name: "own: fault condition", before: unchanged, after: func(v *v1alpha1.LocalVolume) {
			v.Status.Phase = v1alpha1.VolumePhasePending
			v.Status.ObservedGeneration = 1
			meta.SetStatusCondition(&v.Status.Conditions, metav1.Condition{
				Type: ConditionReady, Status: metav1.ConditionFalse, Reason: ReasonFilesystemError,
			})
		}},
		{name: "own: failed", before: unchanged, after: phase(v1alpha1.VolumePhaseFailed)},
		{name: "own: releasing a failed volume", before: phase(v1alpha1.VolumePhaseFailed), after: phase(v1alpha1.VolumePhaseReleasing)},
		{name: "own: cleanup record released", before: phase(v1alpha1.VolumePhaseReleasing),
			after: both(phase(v1alpha1.VolumePhaseReleasing), func(v *v1alpha1.LocalVolume) { v.Status.ReleasedAt = &now })},
		{name: "own: exceeds label set", before: func(v *v1alpha1.LocalVolume) { v.Status.ExceedsRequest = true },
			after: both(func(v *v1alpha1.LocalVolume) { v.Status.ExceedsRequest = true }, setLabel(LabelExceedsRequest, "true"))},
		{name: "own: status ahead of the exceeds label", before: unchanged,
			after: func(v *v1alpha1.LocalVolume) { v.Status.ExceedsRequest = true }},
		{name: "own: exceeds label removed", before: setLabel(LabelExceedsRequest, "true"), after: unchanged},
		{name: "own: force policy consumed", before: setLabel(enforcement.Label, string(enforcement.PolicyForce)), after: unchanged},
		{name: "own: phase derived after an orphan mark cleared", before: phase(v1alpha1.VolumePhaseOrphaned), after: unchanged},

		// What others write and this agent has nothing to do about.
		{name: "orphan mark set", before: unchanged, after: both(phase(v1alpha1.VolumePhaseOrphaned),
			func(v *v1alpha1.LocalVolume) { v.Status.OrphanedAt = &now })},
		{name: "orphan phase asserted again", before: func(v *v1alpha1.LocalVolume) { v.Status.OrphanedAt = &now },
			after: both(phase(v1alpha1.VolumePhaseOrphaned), func(v *v1alpha1.LocalVolume) { v.Status.OrphanedAt = &now })},
		{name: "unrelated label", before: unchanged, after: setLabel("team", "storage")},
		{name: "unrelated finalizer", before: unchanged,
			after: func(v *v1alpha1.LocalVolume) { v.Finalizers = append(v.Finalizers, "example.com/hold") }},

		// What others write and only this agent can act on.
		{name: "cache replay", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.ResourceVersion = "1" }},
		{name: "recreated", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.UID = "uid-2" }},
		{name: "spec", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.Generation = 2 }},
		{name: "deletion requested", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.DeletionTimestamp = &now }},
		{name: "finalizer removed", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.Finalizers = nil }},
		{name: "force policy set", want: true, before: unchanged, after: setLabel(enforcement.Label, string(enforcement.PolicyForce))},
		{name: "exceeds label added by hand", want: true, before: unchanged, after: setLabel(LabelExceedsRequest, "true")},
		{name: "exceeds label removed by hand", want: true,
			before: both(func(v *v1alpha1.LocalVolume) { v.Status.ExceedsRequest = true }, setLabel(LabelExceedsRequest, "true")),
			after:  func(v *v1alpha1.LocalVolume) { v.Status.ExceedsRequest = true }},
		{name: "retained mark set", want: true, before: unchanged, after: func(v *v1alpha1.LocalVolume) { v.Status.RetainedAt = &now }},
		{name: "retained mark cleared", want: true, before: func(v *v1alpha1.LocalVolume) { v.Status.RetainedAt = &now }, after: unchanged},
		{name: "orphan mark cleared", want: true,
			before: both(phase(v1alpha1.VolumePhaseOrphaned), func(v *v1alpha1.LocalVolume) { v.Status.OrphanedAt = &now }),
			after:  phase(v1alpha1.VolumePhaseOrphaned)},
		{name: "orphan mark set and cleared in one step", want: true, before: unchanged, after: phase(v1alpha1.VolumePhaseOrphaned)},
		{name: "taken out of Failed", want: true, before: phase(v1alpha1.VolumePhaseFailed), after: phase(v1alpha1.VolumePhasePending)},
		{name: "releasedAt withdrawn", want: true, before: func(v *v1alpha1.LocalVolume) { v.Status.ReleasedAt = &now }, after: unchanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := settledVolume(), settledVolume()
			after.ResourceVersion = "2"
			tc.before(before)
			tc.after(after)
			got := volumeEvents().Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})
			if got != tc.want {
				t.Fatalf("update passed the filter = %v, want %v", got, tc.want)
			}
		})
	}
}

// Only this node's own LocalVolumeNode, and only when it publishes an identity
// it did not publish before: every LocalVolumeNode is rewritten once a minute.
func TestIdentityEvents(t *testing.T) {
	node := func(name, nodeID string) *v1alpha1.LocalVolumeNode {
		return &v1alpha1.LocalVolumeNode{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     v1alpha1.LocalVolumeNodeStatus{NodeID: nodeID},
		}
	}
	filter := (&VolumeReconciler{NodeName: "worker-07"}).identityEvents()

	for _, tc := range []struct {
		name          string
		before, after *v1alpha1.LocalVolumeNode
		want          bool
	}{
		{name: "first identity", before: node("worker-07", ""), after: node("worker-07", "slot-3"), want: true},
		{name: "new identity", before: node("worker-07", "slot-3"), after: node("worker-07", "slot-4"), want: true},
		{name: "same identity", before: node("worker-07", "slot-3"), after: node("worker-07", "slot-3")},
		{name: "identity withdrawn", before: node("worker-07", "slot-3"), after: node("worker-07", "")},
		{name: "another node", before: node("worker-08", "slot-3"), after: node("worker-08", "slot-4")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := filter.Update(event.UpdateEvent{ObjectOld: tc.before, ObjectNew: tc.after}); got != tc.want {
				t.Fatalf("update passed the filter = %v, want %v", got, tc.want)
			}
		})
	}
	if !filter.Create(event.CreateEvent{Object: node("worker-07", "slot-3")}) {
		t.Error("a LocalVolumeNode first seen with an identity was filtered out")
	}
	if filter.Create(event.CreateEvent{Object: node("worker-07", "")}) || filter.Create(event.CreateEvent{Object: &corev1.Node{}}) {
		t.Error("an object that publishes no identity passed the filter")
	}
}

// A problem is tried again shortly once, and after that at the resync pace.
func TestFaultRetry(t *testing.T) {
	r := &VolumeReconciler{ResyncPeriod: time.Minute}
	volume := settledVolume()
	if got := r.faultRetry(volume, ReasonFilesystemError); got != FaultRetryDelay {
		t.Errorf("first fault: retry after %v, want %v", got, FaultRetryDelay)
	}
	meta.SetStatusCondition(&volume.Status.Conditions, metav1.Condition{
		Type: ConditionReady, Status: metav1.ConditionFalse, Reason: ReasonFilesystemError,
	})
	if got := r.faultRetry(volume, ReasonFilesystemError); got != time.Minute {
		t.Errorf("same fault again: retry after %v, want the resync period", got)
	}
	if got := r.faultRetry(volume, ReasonPoolNotFound); got != FaultRetryDelay {
		t.Errorf("a different fault: retry after %v, want %v", got, FaultRetryDelay)
	}
}
