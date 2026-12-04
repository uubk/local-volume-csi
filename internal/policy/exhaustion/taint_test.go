// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

// verdictAt is needed only by this file's table, so it stays local
// rather than joining the shared fixtures.
func verdictAt(name string, policy v1alpha1.OutOfSpacePolicy, percent int32) PoolVerdict {
	return PoolVerdict{Name: name, Policy: policy, HighWater: 95, LowWater: 85,
		Dwell: 300 * time.Second, Percent: percent, Axis: AxisBlocks, Evaluated: true}
}

func TestPoolVerdictDemand(t *testing.T) {
	cases := []struct {
		name    string
		v       PoolVerdict
		want    Demand
		catches string
	}{
		{"at high water demands", verdictAt("p", v1alpha1.OutOfSpaceNoSchedule, 95), Demands, "> written for >="},
		{"a point under high water holds", verdictAt("p", v1alpha1.OutOfSpaceNoSchedule, 94), Holds, "no hysteresis band"},
		{"a point over low water holds", verdictAt("p", v1alpha1.OutOfSpaceNoSchedule, 86), Holds, "releasing inside the band"},
		{"at low water releases", verdictAt("p", v1alpha1.OutOfSpaceNoSchedule, 85), Releases, "< written for <="},
		{"Disabled releases at any level", verdictAt("p", v1alpha1.OutOfSpaceDisabled, 100), Releases, "a Disabled pool demanding a taint"},
		{"unevaluated releases", PoolVerdict{Name: "p", Policy: v1alpha1.OutOfSpaceNoSchedule, HighWater: 95, LowWater: 85}, Releases,
			"a faulted pool (percent 0) reading as anything but 'no opinion' -- DesiredTaint keeps a standing taint for it separately"},
	}
	for _, tc := range cases {
		if got := tc.v.Demand(); got != tc.want {
			t.Errorf("%s: Demand() = %v, want %v (catches: %s)", tc.name, got, tc.want, tc.catches)
		}
	}
}

func TestDesiredTaint(t *testing.T) {
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	ns, ne := v1alpha1.OutOfSpaceNoSchedule, v1alpha1.OutOfSpaceNoExecute
	cases := []struct {
		name        string
		verdicts    []PoolVerdict
		agentSilent bool // the LocalVolumeNode is absent or stale
		current     *corev1.Taint
		wantAction  TaintAction
		wantEffect  corev1.TaintEffect
		wantAdded   time.Time // zero means "not checked"
		catches     string
	}{
		{
			name: "absent, nothing demands: absent", verdicts: []PoolVerdict{verdictAt("p", ns, 50)},
			wantAction: TaintKeep,
			catches:    "applying a taint on a healthy node",
		},
		{
			name:       "absent, one pool demands NoSchedule: apply with timeAdded now",
			verdicts:   []PoolVerdict{verdictAt("p", ns, 96)},
			wantAction: TaintApply, wantEffect: corev1.TaintEffectNoSchedule, wantAdded: now,
			catches: "not stamping timeAdded, which the dwell is anchored on",
		},
		{
			name:       "absent, two pools demand, one NoExecute: the strongest effect",
			verdicts:   []PoolVerdict{verdictAt("a", ns, 96), verdictAt("b", ne, 97)},
			wantAction: TaintApply, wantEffect: corev1.TaintEffectNoExecute,
			catches: "taking the first pool's effect",
		},
		{
			name:       "present NoSchedule, a pool now demands NoExecute: replace, keep timeAdded",
			verdicts:   []PoolVerdict{verdictAt("p", ne, 96)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Minute)),
			wantAction: TaintReplace, wantEffect: corev1.TaintEffectNoExecute, wantAdded: now.Add(-time.Minute),
			catches: "restamping timeAdded on an effect change, which restarts the dwell",
		},
		{
			name:       "present, same effect demanded: keep",
			verdicts:   []PoolVerdict{verdictAt("p", ns, 96)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Minute)),
			wantAction: TaintKeep,
			catches:    "a write every minute on a node whose state has not changed",
		},
		{
			name:       "present, a pool holds (in the band): keep regardless of dwell",
			verdicts:   []PoolVerdict{verdictAt("p", ns, 90)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Hour)),
			wantAction: TaintKeep,
			catches:    "removing inside the hysteresis band -- the flap hysteresis forbids",
		},
		{
			name:       "present, every pool releases, dwell NOT elapsed: keep",
			verdicts:   []PoolVerdict{verdictAt("p", ns, 80)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-299*time.Second)),
			wantAction: TaintKeep,
			catches:    "ignoring minTaintDurationSeconds",
		},
		{
			name:       "present, every pool releases, dwell elapsed exactly: remove",
			verdicts:   []PoolVerdict{verdictAt("p", ns, 80)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-300*time.Second)),
			wantAction: TaintRemove,
			catches:    "> written for >= at the dwell boundary",
		},
		{
			name:       "present, every pool Disabled: remove IMMEDIATELY, inside the dwell",
			verdicts:   []PoolVerdict{verdictAt("p", v1alpha1.OutOfSpaceDisabled, 99)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Second)),
			wantAction: TaintRemove,
			catches:    "making an operator who disabled the policy wait five minutes",
		},
		{
			name:       "present, every pool Disabled AND none evaluated: remove IMMEDIATELY",
			verdicts:   []PoolVerdict{{Name: "p", Policy: v1alpha1.OutOfSpaceDisabled, HighWater: 95, LowWater: 85, Dwell: 300 * time.Second, Evaluated: false}},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Second)),
			wantAction: TaintRemove,
			catches:    "the allDisabled short-circuit dropped: an unevaluated Disabled pool would then be kept by the stale-data rule instead of removed by the operator's decision",
		},
		{
			name:       "present, the demanding pool is now unevaluated (faulted), dwell elapsed: keep",
			verdicts:   []PoolVerdict{{Name: "p", Policy: ns, HighWater: 95, LowWater: 85, Dwell: 300 * time.Second}},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Hour)),
			wantAction: TaintKeep,
			catches:    "lifting a taint on data that was not measured",
		},
		{
			name: "present, one pool unevaluated (faulted) beside a healthy releasing pool: keep",
			verdicts: []PoolVerdict{
				{Name: "u", Policy: ns, HighWater: 95, LowWater: 85, Dwell: 300 * time.Second},
				verdictAt("e", ns, 10),
			},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "u", now.Add(-time.Hour)),
			wantAction: TaintKeep,
			catches:    "keeping a taint only when NO pool is evaluated -- a faulted pool beside a healthy one would lift it on the healthy one's strength",
		},
		{
			name:        "present, no pools and the agent is silent: keep",
			verdicts:    nil,
			agentSilent: true,
			current:     exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "p", now.Add(-time.Hour)),
			wantAction:  TaintKeep,
			catches:     "lifting a taint on a node nothing is known about",
		},
		{
			name:       "present, the agent reports and no pool selects the node: remove IMMEDIATELY",
			verdicts:   nil,
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoExecute, "gone", now.Add(-time.Second)),
			wantAction: TaintRemove,
			catches: "keeping a taint no pool can ever release, or waiting out a dwell no pool supplies: the agent " +
				"may leave with the pool, and a later pass would then find only a stale status",
		},
		{
			name: "present, a Disabled pool unevaluated (faulted) beside a releasing pool, dwell elapsed: remove",
			verdicts: []PoolVerdict{
				verdictAt("a", ne, 5),
				{Name: "b", Policy: v1alpha1.OutOfSpaceDisabled, HighWater: 95, LowWater: 85, Dwell: 300 * time.Second},
			},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoExecute, "a", now.Add(-time.Hour)),
			wantAction: TaintRemove,
			catches:    "a pool that may not taint holding a taint because its own path is missing",
		},
		{
			name: "present, a Disabled pool unevaluated beside a releasing pool, dwell NOT elapsed: keep",
			verdicts: []PoolVerdict{
				verdictAt("a", ne, 5),
				{Name: "b", Policy: v1alpha1.OutOfSpaceDisabled, HighWater: 95, LowWater: 85, Dwell: 300 * time.Second},
			},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoExecute, "a", now.Add(-299*time.Second)),
			wantAction: TaintKeep,
			catches:    "letting the Disabled pool bypass the dwell of the pool that does taint",
		},
		{
			name: "dwell is the MAX over non-Disabled pools",
			verdicts: []PoolVerdict{
				{Name: "a", Policy: ns, HighWater: 95, LowWater: 85, Dwell: 10 * time.Second, Percent: 50, Evaluated: true},
				{Name: "b", Policy: ns, HighWater: 95, LowWater: 85, Dwell: 600 * time.Second, Percent: 50, Evaluated: true},
				{Name: "c", Policy: v1alpha1.OutOfSpaceDisabled, HighWater: 95, LowWater: 85, Dwell: 3600 * time.Second, Percent: 50, Evaluated: true},
			},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "a", now.Add(-500*time.Second)),
			wantAction: TaintKeep,
			catches:    "taking the demanding pool's dwell (10s) or a Disabled pool's (3600s)",
		},
		{
			name:       "present NoSchedule valued a, b now the sole demander at the same effect: replace the value, keep timeAdded",
			verdicts:   []PoolVerdict{verdictAt("a", ns, 50), verdictAt("b", ns, 97)},
			current:    exhaustiontest.OurTaint(TaintKey, corev1.TaintEffectNoSchedule, "a", now.Add(-time.Minute)),
			wantAction: TaintReplace, wantEffect: corev1.TaintEffectNoSchedule, wantAdded: now.Add(-time.Minute),
			catches: "a Keep that leaves the taint valued for a pool that no longer demands anything",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DesiredTaint(tc.verdicts, !tc.agentSilent, tc.current, now)
			if got.Action != tc.wantAction {
				t.Fatalf("Action = %v, want %v (catches: %s)", got.Action, tc.wantAction, tc.catches)
			}
			if tc.wantEffect != "" {
				if got.Taint == nil || got.Taint.Effect != tc.wantEffect || got.Taint.Key != TaintKey {
					t.Fatalf("Taint = %+v, want effect %s on %s", got.Taint, tc.wantEffect, TaintKey)
				}
			}
			if !tc.wantAdded.IsZero() {
				if got.Taint.TimeAdded == nil || !got.Taint.TimeAdded.Time.Equal(tc.wantAdded) {
					t.Fatalf("TimeAdded = %v, want %v (catches: %s)", got.Taint.TimeAdded, tc.wantAdded, tc.catches)
				}
			}
			if got.Action == TaintApply || got.Action == TaintReplace {
				if got.Pool == "" || got.Taint.Value != got.Pool {
					t.Fatalf("Pool = %q, Value = %q: the taint's value must name the demanding pool", got.Pool, got.Taint.Value)
				}
			}
		})
	}
}

// TestAHandMadeTaintIsStampedThenAges is the hand-made-taint
// correction, walked as a sequence rather than one row: a taint under
// our key with no timeAdded must be stamped with now ONCE and then age
// like any other, never re-anchored on a later pass. The wrong
// implementation ("treated as added now" on every pass) makes now -
// added read as zero forever, so pass 3's release never reaches the
// dwell and the taint is never removed.
func TestAHandMadeTaintIsStampedThenAges(t *testing.T) {
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	ns := v1alpha1.OutOfSpaceNoSchedule
	handMade := &corev1.Taint{Key: TaintKey, Value: "p", Effect: corev1.TaintEffectNoSchedule}

	// Pass 1: the pool releases (80%), but the taint is hand-made -- it
	// is stamped with now regardless of what the verdicts say.
	d1 := DesiredTaint([]PoolVerdict{verdictAt("p", ns, 80)}, true, handMade, now)
	if d1.Action != TaintReplace {
		t.Fatalf("pass 1: Action = %v, want Replace (stamping the hand-made taint)", d1.Action)
	}
	if d1.Taint == nil || d1.Taint.TimeAdded == nil || !d1.Taint.TimeAdded.Time.Equal(now) {
		t.Fatalf("pass 1: TimeAdded = %v, want %v", d1.Taint, now)
	}

	// Pass 2, now+299s: the dwell (300s, verdictAt's default) has NOT
	// elapsed since the stamp -- Keep.
	d2 := DesiredTaint([]PoolVerdict{verdictAt("p", ns, 80)}, true, d1.Taint, now.Add(299*time.Second))
	if d2.Action != TaintKeep {
		t.Fatalf("pass 2 (now+299s): Action = %v, want Keep (catches: re-anchoring timeAdded on pass 1's Replace, or on this pass)", d2.Action)
	}

	// Pass 3, now+300s: the dwell HAS elapsed since the ONE stamp -- Remove.
	d3 := DesiredTaint([]PoolVerdict{verdictAt("p", ns, 80)}, true, d2.Taint, now.Add(300*time.Second))
	if d3.Action != TaintRemove {
		t.Fatalf("pass 3 (now+300s): Action = %v, want Remove (catches: re-anchoring timeAdded every pass, "+
			"which makes now-added read ~0 forever and never reaches the dwell)", d3.Action)
	}
}

// A hand-made taint is stamped before anything else is decided, also on
// a node no pool selects.
func TestAHandMadeTaintWithNoPoolIsStampedThenRemoved(t *testing.T) {
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	handMade := &corev1.Taint{Key: TaintKey, Value: "p", Effect: corev1.TaintEffectNoSchedule}
	stamped := DesiredTaint(nil, true, handMade, now)
	if stamped.Action != TaintReplace || stamped.Taint == nil || stamped.Taint.TimeAdded == nil || !stamped.Taint.TimeAdded.Time.Equal(now) {
		t.Fatalf("first pass = %+v, want Replace stamped %v", stamped, now)
	}
	if next := DesiredTaint(nil, true, stamped.Taint, now.Add(time.Second)); next.Action != TaintRemove {
		t.Fatalf("second pass: Action = %v, want Remove", next.Action)
	}
}

// TestDesiredTaintDoesNotFlapOnAHoveringPool is the synthetic
// sequence, one reading per minute from t0, dwell 300s (verdictAt's
// default): apply once and remove once, never in between, and at the
// SPECIFIC indices that only the correct band-and-dwell interaction
// produces.
func TestDesiredTaintDoesNotFlapOnAHoveringPool(t *testing.T) {
	t0 := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	readings := []int32{80, 96, 84, 90, 90, 90, 90, 84, 84}
	const wantApplyAt, wantRemoveAt = 1, 7
	var current *corev1.Taint
	var applies, removes int
	var applyAt, removeAt = -1, -1
	for i, percent := range readings {
		now := t0.Add(time.Duration(i) * time.Minute)
		d := DesiredTaint([]PoolVerdict{verdictAt("p", v1alpha1.OutOfSpaceNoSchedule, percent)}, true, current, now)
		switch d.Action {
		case TaintApply:
			applies++
			applyAt = i
			current = d.Taint
		case TaintReplace:
			t.Fatalf("minute %d: Replace with one pool and one effect", i)
		case TaintRemove:
			removes++
			removeAt = i
			current = nil
		}
	}
	if applies != 1 || removes != 1 {
		t.Fatalf("applies=%d removes=%d over the sequence, want 1 and 1 (catches: no band, or no dwell)", applies, removes)
	}
	if applyAt != wantApplyAt {
		t.Errorf("applied at index %d, want %d", applyAt, wantApplyAt)
	}
	if removeAt != wantRemoveAt {
		t.Errorf("removed at index %d, want %d (catches: no dwell -- removes at index 2, the first release, still inside the dwell; no hysteresis band -- removes at index 6, the first in-band reading after the dwell has elapsed)", removeAt, wantRemoveAt)
	}
	if current != nil {
		t.Fatalf("still tainted at the end of the sequence: %+v", current)
	}
}

func TestOurTaint(t *testing.T) {
	node := &corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{
		{Key: "node.kubernetes.io/disk-pressure", Effect: corev1.TaintEffectNoSchedule},
		{Key: TaintKey, Value: "default", Effect: corev1.TaintEffectNoExecute},
	}}}
	got := OurTaint(node)
	if got == nil || got.Effect != corev1.TaintEffectNoExecute {
		t.Fatalf("OurTaint = %+v, want ours by key (catches: matching on effect, or on the first taint)", got)
	}
	if OurTaint(&corev1.Node{}) != nil {
		t.Fatal("OurTaint of an untainted node must be nil")
	}
}
