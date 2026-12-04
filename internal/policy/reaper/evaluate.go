// SPDX-License-Identifier: Apache-2.0

// Package reaper decides what to do about orphans: for a LocalVolume
// whose node object no longer exists, Evaluate's Verdict says whether to
// mark or clear Orphaned under the pool's orphanPolicy Retain, and --
// under Delete, after orphanGracePeriod -- whether to unblock a deletion
// that was ALREADY REQUESTED by releasing the node-cleanup finalizer no
// node will ever clear. internal/controller/reaper applies the verdict.
package reaper

import (
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

const (
	// FinalizerNodeCleanup is agent.FinalizerNodeCleanup, restated
	// rather than imported: this package (and internal/controller/reaper,
	// which also reads it) runs in the CONTROLLER binary, which must
	// never link the agent's filesystem and quota seams. Exported
	// because internal/controller/reaper's Reconcile removes it too.
	// constants_test.go pins the two together through a test-only import.
	FinalizerNodeCleanup = "localvolume.k8s.maxf.dev/node-cleanup"

	// ConditionReady is agent.ConditionReady, restated for the same
	// reason and pinned the same way.
	ConditionReady = "Ready"

	// ReasonOrphaned is the Ready condition's reason while the mark
	// stands. Declared HERE, not in internal/node/agent, because the
	// controller is its only writer -- unlike ReasonReleased, which the
	// node writes.
	ReasonOrphaned = "Orphaned"

	// ReasonPending is agent.ReasonPending, restated and pinned: the
	// clear writes it because Pending means "not yet reconciled
	// by the owning node's agent", which is exactly true at that instant.
	ReasonPending = "Pending"

	// DefaultOrphanGracePeriod mirrors the +kubebuilder:default marker on
	// LocalVolumePoolSpec.OrphanGracePeriod, for a pool object whose
	// field is nil -- a pre-default object, or a fake-client fixture.
	DefaultOrphanGracePeriod = time.Hour
)

// Action is what the reconciler does with a verdict.
type Action string

const (
	// ActionStandDown: the pool spec.poolName names does not exist, so
	// the identity key cannot be resolved. Write nothing. The pool
	// delete guard makes this a broken invariant rather than a state
	// the reaper should act on.
	ActionStandDown Action = "StandDown"
	// ActionHold: nothing to write. Verdict.RequeueAfter is set when a
	// Release is pending on time alone.
	ActionHold Action = "Hold"
	// ActionMark: assert the mark -- phase Orphaned, orphanedAt if unset,
	// the condition. Verdict.Transition says whether orphanedAt was
	// unset, which is when the event fires.
	ActionMark Action = "Mark"
	// ActionClear: a Node carries the identity again. Null orphanedAt and,
	// while the phase still reads Orphaned, write the Pending condition;
	// NEVER touch the phase -- the agent re-derives it on its next pass
	// (a clear that wrote Pending would
	// land before a recreated-clean node's first agent pass and hand the
	// data-missing guard the one shape it must let through).
	ActionClear Action = "Clear"
	// ActionRelease: The four conditions hold. The reconciler
	// re-reads Nodes uncached first, then removes the
	// finalizer -- or, on a cleanup record, writes releasedAt for GC to
	// finish.
	ActionRelease Action = "Release"
)

// Verdict is Evaluate's answer.
type Verdict struct {
	Action Action

	// Transition is true on a Mark whose orphanedAt was unset -- the
	// first observation of this orphaning -- so the Warning event fires
	// once, not on every re-assert.
	Transition bool

	// RequeueAfter is how long until a Release becomes due on time
	// alone. Zero everywhere else: every other state change is a watch
	// event on one of the three objects the reconciler watches.
	RequeueAfter time.Duration

	// Message names the reason, for the condition, the event and the log.
	Message string
}

// MatchingNodes counts the Nodes whose label under pool's identity key
// equals nodeID. Zero is the orphan condition; one is healthy; two or
// more is a split brain, which the agents on those nodes already
// refuse and which is NOT a vanished node.
func MatchingNodes(pool *v1alpha1.LocalVolumePool, nodeID string, nodes []corev1.Node) int {
	if pool == nil || nodeID == "" {
		return 0
	}
	key := pools.KeyFor(pool)
	matching := 0
	for i := range nodes {
		if nodes[i].Labels[key] == nodeID {
			matching++
		}
	}
	return matching
}

// GraceFor is the pool's orphanGracePeriod, the default when the field
// is nil (a typed create that omitted it is defaulted by the apiserver;
// a fixture is not), and zero when negative -- the CEL rule refuses a
// negative value at admission, and this clamp makes the reconciler
// safe against an object that predates the rule regardless.
func GraceFor(pool *v1alpha1.LocalVolumePool) time.Duration {
	if pool == nil || pool.Spec.OrphanGracePeriod == nil {
		return DefaultOrphanGracePeriod
	}
	if d := pool.Spec.OrphanGracePeriod.Duration; d > 0 {
		return d
	}
	return 0
}

// Evaluate decides what the controller writes. pool may be nil;
// matchingNodes is MatchingNodes' answer for this volume; now is the
// reconciler's clock.
func Evaluate(volume *v1alpha1.LocalVolume, pool *v1alpha1.LocalVolumePool, matchingNodes int, now time.Time) Verdict {
	if pool == nil {
		return Verdict{
			Action: ActionStandDown,
			Message: fmt.Sprintf("LocalVolumePool %q does not exist, so spec.nodeID %q cannot be "+
				"resolved under any identity key; writing nothing", volume.Spec.PoolName, volume.Spec.NodeID),
		}
	}

	deleting := !volume.DeletionTimestamp.IsZero()
	held := slices.Contains(volume.GetFinalizers(), FinalizerNodeCleanup)
	if deleting && !held {
		return Verdict{Action: ActionHold, Message: "deletion requested and no finalizer holds it; the object is disappearing on its own"}
	}

	marked := volume.Status.OrphanedAt != nil

	if matchingNodes > 0 {
		if marked {
			return Verdict{Action: ActionClear, Message: clearMessage(pool, volume)}
		}
		return Verdict{Action: ActionHold, Message: fmt.Sprintf("%d Node(s) carry %s=%s; not orphaned",
			matchingNodes, pools.KeyFor(pool), volume.Spec.NodeID)}
	}

	// Zero Nodes. Assert the mark whenever any part of it is missing:
	// the field (first observation), the phase (an agent's stale write
	// landed after the mark, the one-pass race), or the condition.
	if !marked || volume.Status.Phase != v1alpha1.VolumePhaseOrphaned || readyReason(volume) != ReasonOrphaned {
		return Verdict{Action: ActionMark, Transition: !marked, Message: markMessage(pool, volume)}
	}

	// Marked and consistent: Delete unblocks a REQUESTED
	// deletion after the grace, and nothing else.
	if pool.Spec.OrphanPolicy != v1alpha1.OrphanDelete {
		return Verdict{Action: ActionHold, Message: fmt.Sprintf("held under orphanPolicy %s of pool %q",
			policyName(pool), pool.Name)}
	}
	if !deleting {
		return Verdict{Action: ActionHold, Message: "orphanPolicy Delete, but no deletion has been requested; " +
			"the reaper never initiates one"}
	}
	if volume.Spec.LegacyCleanup && volume.Status.ReleasedAt != nil {
		return Verdict{Action: ActionHold, Message: "cleanup record already reported released; legacy GC finishes it"}
	}
	due := volume.Status.OrphanedAt.Time.Add(GraceFor(pool))
	if now.Before(due) {
		return Verdict{
			Action:       ActionHold,
			RequeueAfter: due.Sub(now),
			Message: fmt.Sprintf("deletion requested under orphanPolicy Delete; releasing at %s "+
				"(orphanedAt %s + grace %s)", due.UTC().Format(time.RFC3339),
				volume.Status.OrphanedAt.UTC().Format(time.RFC3339), GraceFor(pool)),
		}
	}
	what := "removing the node-cleanup finalizer so the requested deletion completes"
	if volume.Spec.LegacyCleanup {
		what = "declaring the cleanup record's directory gone with the node (status.releasedAt) for legacy GC to finish"
	}
	return Verdict{
		Action: ActionRelease,
		Message: fmt.Sprintf("orphaned since %s, grace %s elapsed, orphanPolicy Delete on pool %q: %s",
			volume.Status.OrphanedAt.UTC().Format(time.RFC3339), GraceFor(pool), pool.Name, what),
	}
}

// markMessage is the Ready condition's message while the mark stands:
// what is missing and what the policy will do about it.
func markMessage(pool *v1alpha1.LocalVolumePool, volume *v1alpha1.LocalVolume) string {
	msg := fmt.Sprintf("no Node carries %s=%s (pool %q): the Node object this identity resolved to "+
		"is gone (deleted, or relabelled), and nothing serves the data until a Node presents the "+
		"identity again; held under orphanPolicy %s",
		pools.KeyFor(pool), volume.Spec.NodeID, pool.Name, policyName(pool))
	if pool.Spec.OrphanPolicy == v1alpha1.OrphanDelete {
		msg += fmt.Sprintf(" -- a deletion already requested is released %s after the mark", GraceFor(pool))
	}
	return msg
}

// clearMessage is the Pending condition's message after a clear.
func clearMessage(pool *v1alpha1.LocalVolumePool, volume *v1alpha1.LocalVolume) string {
	return fmt.Sprintf("a Node again carries %s=%s; awaiting the node agent's re-derivation of the phase",
		pools.KeyFor(pool), volume.Spec.NodeID)
}

func policyName(pool *v1alpha1.LocalVolumePool) v1alpha1.OrphanPolicy {
	if pool.Spec.OrphanPolicy == "" {
		return v1alpha1.OrphanRetain
	}
	return pool.Spec.OrphanPolicy
}

func readyReason(volume *v1alpha1.LocalVolume) string {
	if c := meta.FindStatusCondition(volume.Status.Conditions, ConditionReady); c != nil {
		return c.Reason
	}
	return ""
}
