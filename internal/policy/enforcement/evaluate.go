// SPDX-License-Identifier: Apache-2.0

package enforcement

import (
	"fmt"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Refusal names why a transition to Enforce is not allowed.
type Refusal string

const (
	RefusalNone Refusal = ""

	// RefusalUsageNotFinal is the transition-side half of the rule that usage measured
	// outside phase Ready must not drive enforcement decisions. UsageFromStatus reaches
	// it from every phase but Ready — six of them.
	RefusalUsageNotFinal Refusal = "UsageNotFinal"

	// RefusalUsageUnknown covers a volume no node agent has ever
	// reconciled. Its status is zeroed, which reads as "uses nothing"
	// and is the most dangerous possible misreading.
	RefusalUsageUnknown Refusal = "UsageUnknown"

	RefusalUsageExceedsRequest     Refusal = "UsageExceedsRequest"
	RefusalUsageExceedsInodeRating Refusal = "UsageExceedsInodeRating"
)

// Usage is the observed pair a verdict is computed from, plus the two
// qualifiers that decide whether the pair may be believed at all.
type Usage struct {
	Bytes  int64
	Inodes int64

	// Complete is false while the stamping walk is in progress.
	Complete bool

	// Known is true once an object has an allocated project ID AND a written phase,
	// which is NOT the same as "usage numbers are populated": internal/node/agent writes both
	// before touching the filesystem, so a freshly Pending volume has Known true while
	// every usage field is still zero. Evaluate is saved from misreading that because
	// Complete is false there too, but a caller reading Known alone must not conflate
	// "usage unknown" with "usage is zero".
	Known bool
}

// Limits is what would be applied: the REQUEST and the RATING, never the
// applied limits, which are both zero in the Account mode every
// transitioning volume is leaving.
type Limits struct {
	Bytes  int64
	Inodes int64
}

// Verdict is the answer, with the shortfall on both axes so GrowToActual
// and the operator report can act on it without recomputing.
type Verdict struct {
	Refusal         Refusal
	ShortfallBytes  int64
	ShortfallInodes int64
}

func (v Verdict) Allowed() bool { return v.Refusal == RefusalNone }

// OverridableByForce reports whether the operator's Force label may override THIS
// refusal. Only meaningful when Allowed() is false.
func (v Verdict) OverridableByForce() bool {
	switch v.Refusal {
	case RefusalUsageExceedsRequest, RefusalUsageExceedsInodeRating:
		return true
	default:
		return false
	}
}

// Message names the remedy rather than the rule, which is the house
// style for every refusal an operator reads.
func (v Verdict) Message() string {
	switch v.Refusal {
	case RefusalNone:
		return ""
	case RefusalUsageNotFinal:
		// Phase-blind by construction: Verdict carries a Refusal, not a phase, so this
		// text must stay true for whichever of the six non-Ready phases produced it. It
		// must not assert that a walk is running, true only for Stamping, and must not
		// send an operator staring at a healthy Retained volume looking for a fault.
		return "this volume is not in phase Ready, so its reported usage is not final and " +
			"must not drive an enforcement decision. The phase and its " +
			"condition say why: Pending or Stamping will typically clear on their own; " +
			"Retained is a normal, non-terminal state that returns to Ready once the " +
			"volume is rebound, not a fault; check the condition's reason for any other " +
			"phase"
	case RefusalUsageUnknown:
		return "no node agent has reported usage for this volume yet, so there is nothing " +
			"to check the request against. Wait for the owning node to reconcile it"
	case RefusalUsageExceedsRequest:
		return fmt.Sprintf(
			"the volume holds %d bytes more than spec.requestedBytes, so enforcing would "+
				"return ENOSPC on live data. Grow the request -- label it %s=%s "+
				"-- or shrink the data",
			v.ShortfallBytes, Label, PolicyGrowToActual)
	case RefusalUsageExceedsInodeRating:
		return fmt.Sprintf(
			"the volume holds %d inodes more than status.inodeLimit, so enforcing would "+
				"return ENOSPC on the next file creation even though its byte usage looks "+
				"healthy. Grow the request -- label it %s=%s -- or remove files",
			v.ShortfallInodes, Label, PolicyGrowToActual)
	}
	return string(v.Refusal)
}

// Evaluate answers "may this volume be enforced at these limits, given this usage".
func Evaluate(usage Usage, want Limits) Verdict {
	verdict := Verdict{}
	if usage.Bytes > want.Bytes {
		verdict.ShortfallBytes = usage.Bytes - want.Bytes
	}
	if want.Inodes > 0 && usage.Inodes > want.Inodes {
		verdict.ShortfallInodes = usage.Inodes - want.Inodes
	}

	switch {
	case !usage.Known:
		verdict.Refusal = RefusalUsageUnknown
	case !usage.Complete:
		verdict.Refusal = RefusalUsageNotFinal
	case verdict.ShortfallBytes > 0:
		verdict.Refusal = RefusalUsageExceedsRequest
	case verdict.ShortfallInodes > 0:
		verdict.Refusal = RefusalUsageExceedsInodeRating
	}
	return verdict
}

// UsageFromStatus builds a Usage from what a node agent has published. This is what
// the admission guard and the operator report see; the node agent builds its own from
// a live kernel read, because it is about to mutate and must not trust a field it
// wrote itself.
func UsageFromStatus(volume *v1alpha1.LocalVolume) Usage {
	return Usage{
		Bytes:    volume.Status.UsedBytes,
		Inodes:   volume.Status.InodesUsed,
		Complete: volume.Status.Phase == v1alpha1.VolumePhaseReady,
		Known:    volume.Status.ProjectID != 0 && volume.Status.Phase != "",
	}
}

// LimitsFor is the request and the rating. status.inodeLimit rather than
// status.appliedInodeLimit, which is zero in Account mode -- comparing
// against the applied limit would report every Account volume holding a
// single file as exceeding.
func LimitsFor(volume *v1alpha1.LocalVolume) Limits {
	return Limits{
		Bytes:  volume.Spec.RequestedBytes,
		Inodes: volume.Status.InodeLimit,
	}
}
