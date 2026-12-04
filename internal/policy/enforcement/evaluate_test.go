// SPDX-License-Identifier: Apache-2.0

package enforcement

import (
	"strings"
	"testing"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const (
	gib = int64(1) << 30
)

func TestEvaluateRefusesEveryUnsafeTransition(t *testing.T) {
	// A volume asking for 10 GiB with a 2.6M inode rating.
	want := Limits{Bytes: 10 * gib, Inodes: 2_600_000}

	for _, tc := range []struct {
		name        string
		usage       Usage
		limits      *Limits // nil means the shared `want` above
		wantRefusal Refusal
		catches     string
	}{
		{
			name:        "fits on both axes",
			usage:       Usage{Bytes: 4 * gib, Inodes: 21_000, Complete: true, Known: true},
			wantRefusal: RefusalNone,
			catches:     "an implementation that refuses everything, which would pass every other row here",
		},
		{
			name:        "incomplete usage is refused even though the numbers fit",
			usage:       Usage{Bytes: 4 * gib, Inodes: 21_000, Complete: false, Known: true},
			wantRefusal: RefusalUsageNotFinal,
			catches: "the EDQUOT-mid-walk hazard. A half-stamped " +
				"project reads near zero and passes any usage test, so an " +
				"implementation that checks only the numbers admits it and the " +
				"volume EDQUOTs as the walk stamps past the limit. THIS ROW IS " +
				"THE ONE THAT MATTERS MOST",
		},
		{
			name:        "unknown usage is refused even though the numbers fit",
			usage:       Usage{Bytes: 0, Inodes: 0, Complete: true, Known: false},
			wantRefusal: RefusalUsageUnknown,
			catches: "an implementation that reads a never-reconciled volume's " +
				"zeroed status as 'uses nothing, therefore safe'. Unknown is not safe",
		},
		{
			name:        "over on blocks",
			usage:       Usage{Bytes: 47 * gib, Inodes: 21_000, Complete: true, Known: true},
			wantRefusal: RefusalUsageExceedsRequest,
			catches:     "a missing block comparison",
		},
		{
			name:        "over on inodes while blocks are healthy",
			usage:       Usage{Bytes: 2 * gib, Inodes: 9_400_000, Complete: true, Known: true},
			wantRefusal: RefusalUsageExceedsInodeRating,
			catches: "the named surprise: a volume that passes on blocks and " +
				"fails on inodes. An implementation checking bytes alone admits it, " +
				"and the next file creation returns ENOSPC indistinguishably from a full node",
		},
		{
			name:        "exactly at the limit on both axes is ALLOWED",
			usage:       Usage{Bytes: 10 * gib, Inodes: 2_600_000, Complete: true, Known: true},
			wantRefusal: RefusalNone,
			catches: "a >= where > belongs. bhard is a hard limit AT which the " +
				"volume is legal; refusing here would make a volume sitting exactly " +
				"on its request permanently un-enforceable. No single-token mutation " +
				"kills this row in isolation -- ShortfallBytes is 0 at the boundary " +
				"either way -- but replacing 'case verdict.ShortfallBytes > 0' with " +
				"'case usage.Bytes >= want.Bytes' does, which is this row's real job: " +
				"guarding against exactly that refactor",
		},
		{
			name:        "one byte over is refused",
			usage:       Usage{Bytes: 10*gib + 1, Inodes: 2_600_000, Complete: true, Known: true},
			wantRefusal: RefusalUsageExceedsRequest,
			catches:     "a > where >= belongs -- the mirror of the row above. Both rows are needed to pin the boundary",
		},
		{
			name:        "blocks take precedence when BOTH axes are over",
			usage:       Usage{Bytes: 47 * gib, Inodes: 9_400_000, Complete: true, Known: true},
			wantRefusal: RefusalUsageExceedsRequest,
			catches: "an unstable ordering. The verdict must be deterministic or " +
				"the condition message flaps between two reasons on identical input",
		},
		{
			name:        "a zero inode rating disables the inode axis entirely",
			usage:       Usage{Bytes: 4 * gib, Inodes: 9_400_000, Complete: true, Known: true},
			limits:      &Limits{Bytes: 10 * gib, Inodes: 0},
			wantRefusal: RefusalNone,
			catches: "an implementation that reads a zero rating as \"constrained to " +
				"zero\" rather than \"axis disabled\", which would refuse every " +
				"Account-mode volume holding a single file the moment it " +
				"gained a usage axis to check. Pinning current behaviour, not endorsing " +
				"it -- see Evaluate's doc comment; not reachable via LimitsFor today " +
				"because quota.DeriveInodeLimit floors above zero",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := want
			if tc.limits != nil {
				limits = *tc.limits
			}
			got := Evaluate(tc.usage, limits)
			if got.Refusal != tc.wantRefusal {
				t.Fatalf("got refusal %q, want %q (catches: %s)", got.Refusal, tc.wantRefusal, tc.catches)
			}
			if got.Allowed() != (tc.wantRefusal == RefusalNone) {
				t.Errorf("Allowed() disagrees with Refusal %q", got.Refusal)
			}
			if !got.Allowed() && got.Message() == "" {
				t.Errorf("a refusal must carry a message an operator can act on")
			}
		})
	}
}

func TestEvaluateReportsTheShortfall(t *testing.T) {
	want := Limits{Bytes: 10 * gib, Inodes: 2_600_000}
	got := Evaluate(Usage{Bytes: 47 * gib, Inodes: 9_400_000, Complete: true, Known: true}, want)

	// The shortfall is what GrowToActual needs and what the operator
	// reads. Asserting BOTH axes matters: an implementation that fills
	// in only the axis it refused on leaves GrowToActual solving half
	// the problem.
	if wantBytes := 37 * gib; got.ShortfallBytes != wantBytes {
		t.Errorf("ShortfallBytes = %d, want %d", got.ShortfallBytes, wantBytes)
	}
	if wantInodes := int64(6_800_000); got.ShortfallInodes != wantInodes {
		t.Errorf("ShortfallInodes = %d, want %d", got.ShortfallInodes, wantInodes)
	}
}

func TestEvaluateReportsNoShortfallWhenItFits(t *testing.T) {
	want := Limits{Bytes: 10 * gib, Inodes: 2_600_000}
	got := Evaluate(Usage{Bytes: 4 * gib, Inodes: 21_000, Complete: true, Known: true}, want)
	if got.ShortfallBytes != 0 || got.ShortfallInodes != 0 {
		t.Errorf("a fitting volume must report no shortfall, got %d/%d",
			got.ShortfallBytes, got.ShortfallInodes)
	}
}

// Retained is a normal, non-terminal phase; a refusal must not describe it as a fault.
func TestUsageNotFinalMessageDoesNotMisleadAboutRetained(t *testing.T) {
	got := Verdict{Refusal: RefusalUsageNotFinal}.Message()

	if !strings.Contains(got, "Retained") || !strings.Contains(got, "non-terminal") {
		t.Errorf("message must name Retained as a normal, non-terminal state so an "+
			"operator does not go looking for a problem on a healthy retained volume "+
			"; got %q", got)
	}
	if strings.Contains(got, "any other phase needs looking at") {
		t.Errorf("message must not claim every non-Ready phase needs looking at -- "+
			"that is false for Retained; got %q", got)
	}
}

// TestUsageFromStatus covers all seven phases crossed with {ProjectID:
// 0, ProjectID: non-zero}. Usage is fixed to a value that fits well
// inside limits on both axes, so any refusal in this table can only come
// from Known or Complete -- never from the numbers -- isolating exactly
// what UsageFromStatus is responsible for.
func TestUsageFromStatus(t *testing.T) {
	limits := Limits{Bytes: 10 * gib, Inodes: 2_600_000}

	for _, tc := range []struct {
		name         string
		phase        v1alpha1.VolumePhase
		projectID    uint32
		wantKnown    bool
		wantComplete bool
		wantRefusal  Refusal
		catches      string
	}{
		{
			name: "Pending, no project ID", phase: v1alpha1.VolumePhasePending, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "an implementation that reads Phase alone and calls a Pending " +
				"volume known before a project ID exists for it",
		},
		{
			name: "Pending, project ID allocated", phase: v1alpha1.VolumePhasePending, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "the common case RefusalUsageNotFinal's rename exists to name: a " +
				"volume that faulted back to Pending from Ready still carries a project " +
				"ID and must still be refused, not read as unknown",
		},
		{
			name: "Stamping, no project ID", phase: v1alpha1.VolumePhaseStamping, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "an implementation that reads Phase alone and calls a project-ID-" +
				"less Stamping row known -- unreachable in practice, but the AND must " +
				"hold regardless of reachability",
		},
		{
			name: "Stamping, project ID allocated", phase: v1alpha1.VolumePhaseStamping, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "enforcing quota before the stamping walk completes",
		},
		{
			name: "Ready, no project ID", phase: v1alpha1.VolumePhaseReady, projectID: 0,
			wantKnown: false, wantComplete: true, wantRefusal: RefusalUsageUnknown,
			catches: "an implementation that reads Complete as sufficient on its own " +
				"and skips the Known gate -- unreachable in practice, since Ready " +
				"implies an allocated project ID, but Known must fail closed regardless",
		},
		{
			name: "Ready, project ID allocated", phase: v1alpha1.VolumePhaseReady, projectID: 7,
			wantKnown: true, wantComplete: true, wantRefusal: RefusalNone,
			catches: "an implementation that refuses every phase, which would pass " +
				"every other row in this table",
		},
		{
			name: "Failed, no project ID", phase: v1alpha1.VolumePhaseFailed, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "a missing ProjectID check on a terminal phase",
		},
		{
			name: "Failed, project ID allocated", phase: v1alpha1.VolumePhaseFailed, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "a missing Failed case, and see " +
				"TestUsageNotFinalMessageDoesNotMisleadAboutRetained for the wording " +
				"an operator staring at exactly this phase must not be sent",
		},
		{
			name: "Releasing, no project ID", phase: v1alpha1.VolumePhaseReleasing, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "a missing ProjectID check on a phase that is about to free its ID",
		},
		{
			name: "Releasing, project ID allocated", phase: v1alpha1.VolumePhaseReleasing, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "an implementation missing the Releasing phase from the non-Ready set",
		},
		{
			name: "Orphaned, no project ID", phase: v1alpha1.VolumePhaseOrphaned, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "a missing ProjectID check on a held, un-reconciled phase",
		},
		{
			name: "Orphaned, project ID allocated", phase: v1alpha1.VolumePhaseOrphaned, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "an implementation missing the Orphaned phase from the non-Ready set",
		},
		{
			name: "Retained, no project ID", phase: v1alpha1.VolumePhaseRetained, projectID: 0,
			wantKnown: false, wantComplete: false, wantRefusal: RefusalUsageUnknown,
			catches: "a missing ProjectID check on a phase the spec documents as normal",
		},
		{
			name: "Retained, project ID allocated", phase: v1alpha1.VolumePhaseRetained, projectID: 7,
			wantKnown: true, wantComplete: false, wantRefusal: RefusalUsageNotFinal,
			catches: "an implementation that treats Retained as final because the spec " +
				"calls it non-terminal -- non-terminal is not the same claim as Ready, " +
				"and its last-observed usage is still not from phase Ready",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			volume := &v1alpha1.LocalVolume{}
			volume.Status.Phase = tc.phase
			volume.Status.ProjectID = tc.projectID
			volume.Status.UsedBytes = 4 * gib
			volume.Status.InodesUsed = 21_000

			usage := UsageFromStatus(volume)
			if usage.Known != tc.wantKnown {
				t.Errorf("Known = %v, want %v (catches: %s)", usage.Known, tc.wantKnown, tc.catches)
			}
			if usage.Complete != tc.wantComplete {
				t.Errorf("Complete = %v, want %v (catches: %s)", usage.Complete, tc.wantComplete, tc.catches)
			}
			if got := Evaluate(usage, limits).Refusal; got != tc.wantRefusal {
				t.Errorf("Evaluate(...).Refusal = %q, want %q (catches: %s)", got, tc.wantRefusal, tc.catches)
			}
		})
	}
}

func TestLimitsFor(t *testing.T) {
	for _, tc := range []struct {
		name           string
		requestedBytes int64
		inodeLimit     int64
		want           Limits
		catches        string
	}{
		{
			name:           "reads spec.requestedBytes and status.inodeLimit",
			requestedBytes: 10 * gib, inodeLimit: 2_600_000,
			want: Limits{Bytes: 10 * gib, Inodes: 2_600_000},
			catches: "a field mixup, e.g. reading status.requestedBytes or spec.inodeLimit, " +
				"neither of which exists",
		},
		{
			name:           "a zero status.inodeLimit passes through, not the applied limit",
			requestedBytes: 10 * gib, inodeLimit: 0,
			want: Limits{Bytes: 10 * gib, Inodes: 0},
			catches: "an implementation that substitutes status.appliedInodeLimit when " +
				"status.inodeLimit is zero, which would misreport every Account-mode " +
				"volume as having no inode axis to check at all, rather than a rating " +
				"of zero that Evaluate's own doc comment says disables the axis",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			volume := &v1alpha1.LocalVolume{}
			volume.Spec.RequestedBytes = tc.requestedBytes
			volume.Status.InodeLimit = tc.inodeLimit
			if got := LimitsFor(volume); got != tc.want {
				t.Errorf("LimitsFor = %+v, want %+v (catches: %s)", got, tc.want, tc.catches)
			}
		})
	}
}

// The node agent and admission guard share the same Force override policy.
func TestOverridableByForceDrawsTheLineAtInformedConsent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refusal Refusal
		want    bool
		catches string
	}{
		{
			name: "a byte shortfall is overridable", refusal: RefusalUsageExceedsRequest, want: true,
			catches: "a rule that refuses to honour Force at all, which would remove " +
				"the documented data-affecting override entirely and leave an " +
				"operator with no way to enforce a volume they have decided to " +
				"accept ENOSPC on",
		},
		{
			name: "an inode shortfall is overridable", refusal: RefusalUsageExceedsInodeRating, want: true,
			catches: "a rule that overrides the byte axis but not the inode axis. " +
				"Both state a shortfall the operator can read, so both are equally " +
				"consentable; splitting them would make Force silently partial",
		},
		{
			name: "an incomplete walk is NOT overridable", refusal: RefusalUsageNotFinal, want: false,
			catches: "Force on incomplete usage cannot " +
				"be informed consent: accounted usage mid-walk is ~0 by construction, " +
				"so the limit goes on against nothing and the remaining slices stamp " +
				"real usage straight past it -- with the walk's own chown path exempt " +
				"from the limit and returning success, so nothing reports a problem " +
				"until the TENANT's next write returns ENOSPC",
		},
		{
			name: "unknown usage is NOT overridable", refusal: RefusalUsageUnknown, want: false,
			catches: "the same defect with even less to go on: no node has ever " +
				"reported on this volume, so its zeroed status reads as 'uses " +
				"nothing'. Unknown is not safe, and an operator cannot consent to a " +
				"number nobody has measured",
		},
		{
			name: "an allowed verdict has nothing to override", refusal: RefusalNone, want: false,
			catches: "an implementation returning true by default. RefusalNone has " +
				"nothing to override and callers must only consult this when " +
				"Allowed() is false; false here is the honest answer, not merely the " +
				"convenient one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Verdict{Refusal: tc.refusal}).OverridableByForce(); got != tc.want {
				t.Errorf("OverridableByForce() = %v for %q, want %v (catches: %s)",
					got, tc.refusal, tc.want, tc.catches)
			}
		})
	}
}
