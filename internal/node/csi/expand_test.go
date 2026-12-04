// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

func expandFixture(t *testing.T, mutate ...func(*v1alpha1.LocalVolume)) (*Node, string) {
	t.Helper()

	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-expand")
	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := volumefs.CreateVolumeDir(target); err != nil {
		t.Fatal(err)
	}

	volume := testVolume("pvc-expand", "worker-01", "default", volumePath, mutate...)
	n := newTestNode(t, "worker-01", newFakeMounter(),
		testNode("worker-01", nil), testPool("default", poolRoot), volume)
	return n, target
}

func TestNodeExpandVolumeReturnsInAccountModeWhereAppliedQuotaBytesStaysZero(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Spec.QuotaMode = v1alpha1.QuotaModeAccount
		v.Spec.RequestedBytes = 20 << 30
		v.Generation = 4
		v.Status.ObservedGeneration = 4
		v.Status.Phase = v1alpha1.VolumePhaseReady
		// What the kernel actually holds in Account mode.
		v.Status.AppliedQuotaBytes = 0
		v.Status.AppliedInodeLimit = 0
	})

	resp, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
		CapacityRange: &csispec.CapacityRange{RequiredBytes: 20 << 30},
	})
	if err != nil {
		t.Fatalf("NodeExpandVolume did not return for a converged Account-mode volume: %v\n"+
			"a wait keyed on status.appliedQuotaBytes hangs here forever, because "+
			"that field is fixed at 0 in the mode the whole preflight runs in", err)
	}
	if resp.GetCapacityBytes() != 20<<30 {
		t.Fatalf("capacity_bytes = %d, want spec.requestedBytes (%d)",
			resp.GetCapacityBytes(), int64(20)<<30)
	}
}

// The converse: a volume the agent has NOT caught up with must not
// return early. Without this row, an implementation that skips the wait
// entirely passes the test above.
func TestNodeExpandVolumeWaitsForTheAgentToCatchUp(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 5
		// The agent has processed generation 4 and not yet 5: the spec
		// was patched by ControllerExpandVolume and the reconcile has
		// not run.
		v.Status.ObservedGeneration = 4
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})

	_, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if err == nil {
		t.Fatal("returned before the agent had observed the new generation; kubelet " +
			"clears FileSystemResizePending on this call, so returning early reports " +
			"a resize that has not happened")
	}
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("error code = %v, want DeadlineExceeded", got)
	}
}

// A caller's own deadline must win over ExpandTimeout, or a caller that
// asks for a fast failure waits the full default instead. Same idiom as
// internal/controller/csi's TestCreateVolumeHonoursTheCallersDeadline.
func TestNodeExpandVolumeHonoursTheCallersDeadline(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 5
		// Never converges: the fixture's own 2s ExpandTimeout would be
		// the thing that returns here if the caller's shorter deadline
		// were ignored.
		v.Status.ObservedGeneration = 4
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := n.NodeExpandVolume(ctx, &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("error code = %v, want DeadlineExceeded", got)
	}
	// The bound is what makes this observable: without it, an
	// implementation that ignored the caller's context and fell through
	// to the fixture's 2s ExpandTimeout would still return
	// DeadlineExceeded, just late — the assertion above alone would not
	// catch it.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waited %v; the caller's deadline was ignored in favour of "+
			"ExpandTimeout", elapsed)
	}
}

// TestNodeExpandVolumeDoesNotClipACallersLongerDeadline pins the
// direction that actually requires the "if _, ok:= ctx.Deadline(); !ok"
// guard in waitForGeneration.
func TestNodeExpandVolumeDoesNotClipACallersLongerDeadline(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 5
		v.Status.ObservedGeneration = 4
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})
	// Shorter than the caller's deadline below, so a correct
	// implementation must never let this govern the wait.
	n.ExpandTimeout = 150 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// The agent catches up after ExpandTimeout would have fired, but
	// well within the caller's own deadline.
	go func() {
		time.Sleep(300 * time.Millisecond)
		var volume v1alpha1.LocalVolume
		if err := n.Client.Get(context.Background(), client.ObjectKey{Name: "pvc-expand"}, &volume); err != nil {
			return
		}
		volume.Status.ObservedGeneration = volume.Generation
		_ = n.Client.Status().Update(context.Background(), &volume)
	}()

	start := time.Now()
	_, err := n.NodeExpandVolume(ctx, &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if err != nil {
		t.Fatalf("NodeExpandVolume: %v, want success — the caller's own 2s deadline "+
			"had not expired, and ExpandTimeout must never cap it shorter", err)
	}
	// The lower bound is what makes this evidence rather than
	// coincidence: a run that returned before the background update at
	// ~300ms could only have done so by way of the 150ms ExpandTimeout
	// governing the wait, which is the exact bug this test exists to
	// catch.
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("returned in %v, before the background convergence at ~300ms", elapsed)
	}
}

// The condition is observedGeneration >= metadata.generation, not
// ==. A correct agent never reports a generation it has not observed, so
// it never writes an ahead value — but that is a convention the agent's
// own reconciler upholds, not something the apiserver enforces: nothing
// stops a status write from setting observedGeneration past the object's
// current generation, and driving one through envtest would only prove
// the apiserver's permissiveness, not this RPC's behaviour.
func TestNodeExpandVolumeAcceptsObservedGenerationAheadOfGeneration(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 3
		v.Status.ObservedGeneration = 5
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})

	if _, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	}); err != nil {
		t.Fatalf("NodeExpandVolume: %v, want success — an agent that has observed a "+
			"generation at or beyond the volume's current one has already caught up "+
			"", err)
	}
}

// Ready is half the condition, and this row is what makes it half rather
// than decoration: observedGeneration alone is satisfied by an agent
// that processed the revision and FAILED.
func TestNodeExpandVolumeWaitsForReadyNotJustTheGeneration(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 3
		v.Status.ObservedGeneration = 3
		v.Status.Phase = v1alpha1.VolumePhasePending
	})

	_, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("error code = %v, want DeadlineExceeded — observedGeneration alone "+
			"is satisfied by an agent that processed the revision and did not succeed", got)
	}
}

// Failed is terminal, so waiting out the deadline would turn
// a clear, actionable fault into an opaque timeout.
func TestNodeExpandVolumeFailsFastOnAFailedVolume(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 3
		v.Status.ObservedGeneration = 3
		v.Status.Phase = v1alpha1.VolumePhaseFailed
		v.Status.Conditions = []metav1.Condition{{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "ProjectIDCollision",
			Message:            "another allocator owns project 4242",
			LastTransitionTime: metav1.Now(),
		}}
	})

	start := time.Now()
	_, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
	// The fixture's ExpandTimeout is two seconds; anything close to it
	// means the implementation waited rather than recognising a terminal
	// phase.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %v to reject a Failed volume; it waited out the deadline "+
			"instead of failing fast", elapsed)
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, "ProjectIDCollision") {
		t.Fatalf("message = %q, want the Ready condition's reason — an operator "+
			"reads the reason first", msg)
	}
}

// A capacity_range above spec.requestedBytes means
// ControllerExpandVolume never happened, and no amount of waiting fixes
// that. Folding it into the wait would reintroduce this section's own
// hang under a different cause.
func TestNodeExpandVolumeRefusesACapacityTheControllerHasNotAdmitted(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Spec.RequestedBytes = 1 << 30
		v.Generation = 1
		v.Status.ObservedGeneration = 1
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})

	start := time.Now()
	_, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
		CapacityRange: &csispec.CapacityRange{RequiredBytes: 10 << 30},
	})
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %v; this must fail immediately rather than wait, or it becomes "+
			"the hang this exists to prevent", elapsed)
	}
}

// An absent capacity_range is legal and means "whatever the volume is
// now". The wrong implementation treats GetRequiredBytes()'s zero value
// as a request for zero bytes and rejects it — or, worse, compares it
// the other way and rejects every well-formed call.
func TestNodeExpandVolumeAcceptsAnAbsentCapacityRange(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Spec.RequestedBytes = 7 << 30
		v.Generation = 2
		v.Status.ObservedGeneration = 2
		v.Status.Phase = v1alpha1.VolumePhaseReady
	})

	resp, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCapacityBytes() != 7<<30 {
		t.Fatalf("capacity_bytes = %d, want spec.requestedBytes (%d) — the response "+
			"reports what the CR holds, not what the request asked for",
			resp.GetCapacityBytes(), int64(7)<<30)
	}
}

func TestNodeExpandVolumeRejectsMalformedRequests(t *testing.T) {
	n, target := expandFixture(t)

	for _, tc := range []struct {
		name     string
		req      *csispec.NodeExpandVolumeRequest
		wantCode codes.Code
	}{
		{
			name:     "no volume id",
			req:      &csispec.NodeExpandVolumeRequest{VolumePath: target},
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "no volume path",
			req:      &csispec.NodeExpandVolumeRequest{VolumeId: "pvc-expand"},
			wantCode: codes.InvalidArgument,
		},
		{
			name:     "an unknown volume",
			req:      &csispec.NodeExpandVolumeRequest{VolumeId: "pvc-nope", VolumePath: "some/path"},
			wantCode: codes.NotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := n.NodeExpandVolume(context.Background(), tc.req)
			if got := status.Code(err); got != tc.wantCode {
				t.Fatalf("error code = %v, want %v", got, tc.wantCode)
			}
		})
	}
}

// TestNodeExpandVolumeReturnsForARetainedVolume is the second
// gate: the same derivation argument as the publish gate, the same race
// after a rebind.
func TestNodeExpandVolumeReturnsForARetainedVolume(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 3
		v.Status.ObservedGeneration = 3
		v.Status.Phase = v1alpha1.VolumePhaseRetained
	})

	resp, err := n.NodeExpandVolume(context.Background(), &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if err != nil {
		t.Fatalf("NodeExpandVolume on a Retained volume: %v", err)
	}
	if resp.GetCapacityBytes() != 1<<30 {
		t.Fatalf("capacity_bytes = %d, want spec.requestedBytes (%d)",
			resp.GetCapacityBytes(), int64(1)<<30)
	}
}

// TestNodeExpandVolumeWaitsOnAnOrphanedVolume: the wait accepts Ready
// and Retained and keeps waiting on Orphaned until the
// caller's deadline, for publish.go's reason.
func TestNodeExpandVolumeWaitsOnAnOrphanedVolume(t *testing.T) {
	n, target := expandFixture(t, func(v *v1alpha1.LocalVolume) {
		v.Generation = 3
		v.Status.ObservedGeneration = 3
		v.Status.Phase = v1alpha1.VolumePhaseOrphaned
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := n.NodeExpandVolume(ctx, &csispec.NodeExpandVolumeRequest{
		VolumeId: "pvc-expand", VolumePath: target,
	})
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("error code = %v (%v), want DeadlineExceeded -- the wait must not return on Orphaned", got, err)
	}
}
