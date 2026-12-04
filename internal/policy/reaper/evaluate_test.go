// SPDX-License-Identifier: Apache-2.0

package reaper

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/reaper/reapertest"
)

func TestMatchingNodes(t *testing.T) {
	pool := reapertest.TestPool(v1alpha1.OrphanRetain, nil)
	for _, tc := range []struct {
		name    string
		pool    *v1alpha1.LocalVolumePool
		nodeID  string
		nodes   []corev1.Node
		want    int
		catches string
	}{
		{
			name: "one node carries the value under the pool's key", pool: pool, nodeID: reapertest.TestNodeID,
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", reapertest.TestNodeID)}, want: 1,
			catches: "a resolver comparing the Node NAME rather than its label value -- the " +
				"fixture's name is node-a, never worker-07",
		},
		{
			name: "no node carries it", pool: pool, nodeID: reapertest.TestNodeID,
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", "worker-08")}, want: 0,
			catches: "a resolver that matches any labelled node",
		},
		{
			name: "two nodes carry it: two, not one and not zero", pool: pool, nodeID: reapertest.TestNodeID,
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", reapertest.TestNodeID), reapertest.NodeCarrying("node-b", reapertest.TestNodeID)}, want: 2,
			catches: "a boolean resolver that reads " +
				"ambiguity as absence -- a split brain is not a vanished node",
		},
		{
			name: "the value under the DEFAULT key does not count", pool: pool, nodeID: "node-a",
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", "worker-08")}, want: 0,
			catches: "a resolver hard-coding kubernetes.io/hostname instead of pools.KeyFor",
		},
		{
			name: "an empty nodeID matches nothing, not a node missing the label", pool: pool, nodeID: "",
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", "")}, want: 0,
			catches: "reading a missing label as the empty string and matching it against an " +
				"empty identity",
		},
		{
			name: "a nil pool matches nothing", pool: nil, nodeID: reapertest.TestNodeID,
			nodes: []corev1.Node{reapertest.NodeCarrying("node-a", reapertest.TestNodeID)}, want: 0,
			catches: "a nil dereference, or a fallback to the default key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := MatchingNodes(tc.pool, tc.nodeID, tc.nodes); got != tc.want {
				t.Errorf("MatchingNodes = %d, want %d (catches: %s)", got, tc.want, tc.catches)
			}
		})
	}
}

func TestGraceFor(t *testing.T) {
	if got := GraceFor(reapertest.TestPool(v1alpha1.OrphanRetain, nil)); got != DefaultOrphanGracePeriod {
		t.Errorf("nil field: %v, want the default %v", got, DefaultOrphanGracePeriod)
	}
	if got := GraceFor(reapertest.TestPool(v1alpha1.OrphanRetain, reapertest.Duration(30*time.Minute))); got != 30*time.Minute {
		t.Errorf("30m: %v", got)
	}
	if got := GraceFor(reapertest.TestPool(v1alpha1.OrphanRetain, reapertest.Duration(-time.Hour))); got != 0 {
		t.Errorf("negative: %v, want 0 (clamped; the CEL rule is belt-and-braces)", got)
	}
	if got := GraceFor(nil); got != DefaultOrphanGracePeriod {
		t.Errorf("nil pool: %v, want the default", got)
	}
}

func TestEvaluate(t *testing.T) {
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	retain := reapertest.TestPool(v1alpha1.OrphanRetain, reapertest.Duration(time.Hour))
	del := reapertest.TestPool(v1alpha1.OrphanDelete, reapertest.Duration(time.Hour))
	longAgo := now.Add(-2 * time.Hour)
	recently := now.Add(-30 * time.Minute)

	for _, tc := range []struct {
		name       string
		volume     *v1alpha1.LocalVolume
		pool       *v1alpha1.LocalVolumePool
		matching   int
		want       Action
		transition bool
		requeue    time.Duration
		catches    string
	}{
		{
			name: "pool missing: StandDown", volume: reapertest.OrphanVolume("nopool"), pool: nil, matching: 0,
			want: ActionStandDown,
			catches: "marking a volume whose identity key cannot be resolved -- a broken " +
				"invariant, not a vanished node",
		},
		{
			name: "identity resolves, unmarked: Hold", volume: reapertest.OrphanVolume("fine"), pool: retain, matching: 1,
			want: ActionHold, catches: "marking a healthy volume",
		},
		{
			name: "identity resolves on TWO nodes, unmarked: Hold", volume: reapertest.OrphanVolume("split"), pool: retain, matching: 2,
			want: ActionHold, catches: "reading a split brain as an orphan",
		},
		{
			name: "identity resolves, marked: Clear", volume: reapertest.WithOrphanMark(reapertest.OrphanVolume("back"), longAgo), pool: retain, matching: 1,
			want: ActionClear, catches: "a one-way mark; the node-returns path",
		},
		{
			name: "no node, unmarked, Ready: Mark with transition", volume: reapertest.OrphanVolume("gone"), pool: retain, matching: 0,
			want: ActionMark, transition: true, catches: "not marking at all",
		},
		{
			name: "no node, unmarked, Failed: Mark", volume: reapertest.WithPhase(reapertest.OrphanVolume("failed"), v1alpha1.VolumePhaseFailed), pool: retain, matching: 0,
			want: ActionMark, transition: true,
			catches: "a mark that skips Failed -- every Failed route re-derives from the " +
				"filesystem when the node returns, so the phase describes the situation",
		},
		{
			name: "no node, unmarked, Releasing: Mark", volume: reapertest.WithPhase(reapertest.OrphanVolume("rel"), v1alpha1.VolumePhaseReleasing), pool: retain, matching: 0,
			want: ActionMark, transition: true, catches: "a mark that skips a deletion in flight",
		},
		{
			name:   "no node, marked and consistent, Retain: Hold, no requeue",
			volume: reapertest.WithOrphanMark(reapertest.OrphanVolume("held"), longAgo), pool: retain, matching: 0,
			want: ActionHold, catches: "returning Mark on a mark that is already complete -- this row " +
				"resolves Mark-vs-Hold and nothing else; the restamp and the repeated event are the " +
				"reconciler's, pinned by TestReconcileReassertsThePhaseAnAgentOverwrote",
		},
		{
			name:   "no node, marked but the agent rewrote the phase Ready: Mark WITHOUT transition",
			volume: reapertest.WithPhase(reapertest.WithOrphanMark(reapertest.OrphanVolume("raced"), longAgo), v1alpha1.VolumePhaseReady), pool: retain, matching: 0,
			want: ActionMark, transition: false,
			catches: "leaving the phase Ready on a marked volume until the next resync, or " +
				"firing a second Orphaned event for the same orphaning (the re-assert)",
		},
		{
			name:   "no node, marked, Delete, deletion requested, grace elapsed: Release",
			volume: reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("release"), longAgo)), pool: del, matching: 0,
			want: ActionRelease, catches: "never releasing under Delete",
		},
		{
			name:   "no node, marked, Delete, deletion requested, grace NOT elapsed: Hold with the remaining grace",
			volume: reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("wait"), recently)), pool: del, matching: 0,
			want: ActionHold, requeue: 30 * time.Minute,
			catches: "releasing before the grace, or holding with no timer (the expiry is the " +
				"one event nothing emits)",
		},
		{
			name:   "grace boundary: exactly orphanedAt + grace releases",
			volume: reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("edge"), now.Add(-time.Hour))), pool: del, matching: 0,
			want: ActionRelease, catches: "an off-by-one that holds forever at the boundary",
		},
		{
			name:   "no node, marked, Delete, NO deletion requested: Hold, no requeue",
			volume: reapertest.WithOrphanMark(reapertest.OrphanVolume("nodel"), longAgo), pool: del, matching: 0,
			want: ActionHold,
			catches: "the reaper INITIATING a deletion, or clearing a finalizer nobody is " +
				"waiting on: Delete unblocks, it never starts",
		},
		{
			name:   "no node, marked, Retain, deletion requested, grace elapsed: Hold",
			volume: reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("retain"), longAgo)), pool: retain, matching: 0,
			want: ActionHold, catches: "releasing under Retain",
		},
		{
			name:   "no node, marked, Delete, deletion requested, grace elapsed, NO finalizer: Hold",
			volume: withoutFinalizer(reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("nofin"), longAgo))), pool: del, matching: 0,
			want: ActionHold, catches: "writing to an object that is disappearing on its own",
		},
		{
			name:   "cleanup record, no node, unmarked: Mark",
			volume: reapertest.CleanupRecord("gc"), pool: retain, matching: 0,
			want: ActionMark, transition: true,
			catches: "skipping orphaned cleanup records instead of marking them",
		},
		{
			name:   "cleanup record, marked, Delete, grace elapsed: Release (the signal, not the finalizer)",
			volume: reapertest.WithOrphanMark(reapertest.CleanupRecord("gcrel"), longAgo), pool: del, matching: 0,
			want: ActionRelease, catches: "never releasing a cleanup record",
		},
		{
			name:   "cleanup record, marked, Delete, grace elapsed, ALREADY released: Hold",
			volume: withReleased(reapertest.WithOrphanMark(reapertest.CleanupRecord("gcdone"), longAgo)), pool: del, matching: 0,
			want: ActionHold, catches: "restamping releasedAt every pass while GC finishes",
		},
		{
			name:   "grace omitted on the pool reads as the default, not zero",
			volume: reapertest.WithDeletionRequested(reapertest.WithOrphanMark(reapertest.OrphanVolume("dflt"), recently)), pool: reapertest.TestPool(v1alpha1.OrphanDelete, nil), matching: 0,
			want: ActionHold, requeue: 30 * time.Minute,
			catches: "a nil grace read as zero, releasing immediately on a pool the typed " +
				"client created without the field",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.volume, tc.pool, tc.matching, now)
			if got.Action != tc.want {
				t.Fatalf("action = %q, want %q (catches: %s)\nmessage: %s", got.Action, tc.want, tc.catches, got.Message)
			}
			if got.Transition != tc.transition {
				t.Errorf("transition = %v, want %v (catches: %s)", got.Transition, tc.transition, tc.catches)
			}
			if got.RequeueAfter != tc.requeue {
				t.Errorf("requeueAfter = %v, want %v (catches: %s)", got.RequeueAfter, tc.requeue, tc.catches)
			}
			if got.Message == "" {
				t.Errorf("empty message")
			}
		})
	}
}

// TestMarkMessageNamesTheIdentityAndThePolicy: the condition is the
// operator's whole explanation, so it must name what is missing (the
// key and the value) and what will happen (the policy).
func TestMarkMessageNamesTheIdentityAndThePolicy(t *testing.T) {
	msg := markMessage(reapertest.TestPool(v1alpha1.OrphanDelete, reapertest.Duration(time.Hour)), reapertest.OrphanVolume("m"))
	for _, want := range []string{reapertest.TestIdentityKey + "=" + reapertest.TestNodeID, reapertest.TestPoolName, "Delete", "1h"} {
		if !strings.Contains(msg, want) {
			t.Errorf("mark message %q does not name %q", msg, want)
		}
	}
	held := markMessage(reapertest.TestPool(v1alpha1.OrphanRetain, nil), reapertest.OrphanVolume("m"))
	if !strings.Contains(held, "Retain") || strings.Contains(held, "1h") {
		t.Errorf("Retain message %q should name the policy and no grace", held)
	}
}

// withoutFinalizer and withReleased are needed only by this file's
// table, unlike reapertest's builders, which internal/controller/reaper's
// tests need too.
func withoutFinalizer(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Finalizers = nil
	return lv
}

// withReleased is a cleanup record whose signal is already written.
func withReleased(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	now := metav1.Now()
	lv.Status.ReleasedAt = &now
	return lv
}
