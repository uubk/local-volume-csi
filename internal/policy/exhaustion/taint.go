// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Demand is one pool's opinion about the node's taint.
type Demand int

const (
	// Releases: the pool is at or below its low water, or its policy is
	// Disabled, or it was not evaluated. DesiredTaint lets an unevaluated
	// pool whose policy taints hold a standing taint all the same.
	Releases Demand = iota
	// Holds: strictly between low and high water. A standing taint stays.
	Holds
	// Demands: at or above high water under a policy that taints.
	Demands
)

func (d Demand) String() string {
	switch d {
	case Holds:
		return "Holds"
	case Demands:
		return "Demands"
	}
	return "Releases"
}

// PoolVerdict is one pool's fullness against its effective policy, for a
// pool that selects the node.
type PoolVerdict struct {
	Name      string
	Policy    v1alpha1.OutOfSpacePolicy
	HighWater int32
	LowWater  int32
	Dwell     time.Duration
	// Percent and Axis are Fullness.Max(); Evaluated is PoolFullness's ok.
	Percent   int32
	Axis      string
	Evaluated bool

	// Fullness is both axes; Percent and Axis are its Max(). The pool
	// events are per axis and read this; the taint reads the max.
	Fullness Fullness
}

// taints reports whether the pool's policy lets it claim the taint.
func (v PoolVerdict) taints() bool {
	return v.Policy != v1alpha1.OutOfSpaceDisabled && v.Policy != ""
}

// Demand applies the table to one pool.
func (v PoolVerdict) Demand() Demand {
	if !v.Evaluated || !v.taints() {
		return Releases
	}
	switch {
	case v.Percent >= v.HighWater:
		return Demands
	case v.Percent <= v.LowWater:
		return Releases
	}
	return Holds
}

// TaintAction is what the reconciler does to the Node.
type TaintAction string

const (
	TaintKeep    TaintAction = "Keep"
	TaintApply   TaintAction = "Apply"
	TaintReplace TaintAction = "Replace"
	TaintRemove  TaintAction = "Remove"
)

// TaintDecision is DesiredTaint's answer. Taint is the desired taint
// (nil for absent); Pool, Percent and Axis describe the demanding pool
// for the event message on Apply and Replace. Unclaimed is set on a
// Remove that rests on no pool being left whose policy taints, rather
// than on measurements and the dwell.
type TaintDecision struct {
	Taint     *corev1.Taint
	Action    TaintAction
	Pool      string
	Percent   int32
	Axis      string
	Unclaimed bool
}

// OurTaint returns the node's taint under TaintKey, or nil.
func OurTaint(node *corev1.Node) *corev1.Taint {
	for i := range node.Spec.Taints {
		if node.Spec.Taints[i].Key == TaintKey {
			t := node.Spec.Taints[i]
			return &t
		}
	}
	return nil
}

// DesiredTaint is the state table. verdicts covers every pool that
// selects the node; agentReporting is whether the node's agent is
// refreshing its status.
//
// Only pools whose policy taints have a say. The taint is present with
// NoExecute if any demanding pool's policy is NoExecute, else NoSchedule
// if any pool demands; else kept if it stands and any of them holds or
// is unevaluated, or the dwell -- the longest of their minTaintDuration
// -- has not elapsed since timeAdded; else absent.
//
// With no such pool the taint goes at once. No minTaintDuration is left
// to honour, and waiting could pin the taint: an agent whose DaemonSet
// follows the pool's node label leaves with the pool, and its status is
// stale before a default dwell ends. The exception is a node that no
// pool selects and whose agent is silent, which keeps its taint.
func DesiredTaint(verdicts []PoolVerdict, agentReporting bool, current *corev1.Taint, now time.Time) TaintDecision {
	var strongest *PoolVerdict
	anyTaints, anyHolds := false, false
	var dwell time.Duration
	for i := range verdicts {
		v := &verdicts[i]
		if !v.taints() {
			continue
		}
		anyTaints = true
		dwell = max(dwell, v.Dwell)
		if !v.Evaluated {
			anyHolds = true
		}
		switch v.Demand() {
		case Demands:
			if strongest == nil || (v.Policy == v1alpha1.OutOfSpaceNoExecute && strongest.Policy != v1alpha1.OutOfSpaceNoExecute) {
				strongest = v
			}
		case Holds:
			anyHolds = true
		}
	}

	// A hand-made taint (no timeAdded) is anchored HERE, on this pass,
	// and never again: every other branch below assumes current.TimeAdded
	// is non-nil once current is non-nil. Without this the release branch
	// re-anchored added at now on EVERY pass (now - now is never >=
	// dwell), so a hand-made taint was never removed.
	if current != nil && current.TimeAdded == nil {
		added := metav1.NewTime(now)
		decision := TaintDecision{
			Action: TaintReplace,
			Taint:  &corev1.Taint{Key: TaintKey, Value: current.Value, Effect: current.Effect, TimeAdded: &added},
			Pool:   current.Value,
		}
		if strongest != nil {
			decision.Percent, decision.Axis = strongest.Percent, strongest.Axis
		}
		return decision
	}

	if strongest != nil {
		effect := corev1.TaintEffectNoSchedule
		if strongest.Policy == v1alpha1.OutOfSpaceNoExecute {
			effect = corev1.TaintEffectNoExecute
		}
		decision := TaintDecision{Pool: strongest.Name, Percent: strongest.Percent, Axis: strongest.Axis}
		added := metav1.NewTime(now)
		if current != nil {
			if current.TimeAdded != nil {
				added = *current.TimeAdded
			}
			if current.Effect == effect && current.Value == strongest.Name {
				decision.Action = TaintKeep
				decision.Taint = current
				return decision
			}
			decision.Action = TaintReplace
		} else {
			decision.Action = TaintApply
		}
		decision.Taint = &corev1.Taint{Key: TaintKey, Value: strongest.Name, Effect: effect, TimeAdded: &added}
		return decision
	}

	if current == nil {
		return TaintDecision{Action: TaintKeep}
	}
	if !anyTaints && (len(verdicts) > 0 || agentReporting) {
		return TaintDecision{Action: TaintRemove, Unclaimed: true}
	}
	if !anyTaints || anyHolds {
		return TaintDecision{Action: TaintKeep, Taint: current}
	}
	added := now
	if current.TimeAdded != nil {
		added = current.TimeAdded.Time
	}
	if now.Sub(added) >= dwell {
		return TaintDecision{Action: TaintRemove}
	}
	return TaintDecision{Action: TaintKeep, Taint: current}
}
