//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// The reaper's restated constants, restated once more here rather than
// imported: test/e2e imports neither internal/policy/reaper nor
// internal/node/agent (the latter would link the agent's Linux seams on
// the macOS host). TWO of the five have a pin behind them --
// internal/policy/reaper's constants_test.go ties its FinalizerNodeCleanup and
// ConditionReady to internal/node/agent's, which is what orphanFinalizer
// and orphanReadyType restate.
const (
	orphanFinalizer  = "localvolume.k8s.maxf.dev/node-cleanup"
	orphanReadyType  = "Ready"
	orphanReason     = "Orphaned"
	orphanEvent      = "Orphaned"
	orphanReleaseEvt = "OrphanReleased"
)

// A LocalVolume hand-created with the node-cleanup finalizer and a
// spec.nodeID no Node presents is, to the reaper, a volume whose node
// was deleted.
func TestAnOrphanedVolumeIsHeldUnderRetainAndReleasedUnderDelete(t *testing.T) {
	ctx := context.Background()
	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	ghost := "e2e-ghost-" + suffix
	name := "pvc-e2e-orphan-" + suffix

	lv := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			// Set at creation, as legacy GC sets it: no agent will ever
			// add it to a volume it does not claim, and the release
			// half of this test is about this finalizer.
			Finalizers: []string{orphanFinalizer},
		},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            ghost,
			PoolName:          e2ePoolName,
			Path:              e2ePoolPath + "/" + name,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeAccount,
			Provenance:        v1alpha1.ProvenanceNative,
		},
	}
	if err := crClient.Create(ctx, lv); err != nil {
		t.Fatalf("creating the synthetic LocalVolume: %v", err)
	}
	// Registered FIRST so it runs LAST, which puts the pool restore
	// ahead of the finalizer strip. The reason is the SHARED pool, not
	// this volume: e2ePoolName is the one pool every test in this
	// package uses, and step 4 leaves it at Delete with a 5s grace.
	t.Cleanup(func() {
		pollUntil(t, 2*time.Minute, "the synthetic LocalVolume to be gone",
			func(ctx context.Context) (bool, string) {
				var current v1alpha1.LocalVolume
				err := crClient.Get(ctx, types.NamespacedName{Name: name}, &current)
				if apierrors.IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, fmt.Sprintf("reading it: %v", err)
				}
				if len(current.Finalizers) != 0 {
					current.Finalizers = nil
					if err := crClient.Update(ctx, &current); err != nil && !apierrors.IsNotFound(err) {
						return false, fmt.Sprintf("stripping the finalizer: %v", err)
					}
				}
				if current.DeletionTimestamp.IsZero() {
					if err := crClient.Delete(ctx, &current); err != nil && !apierrors.IsNotFound(err) {
						return false, fmt.Sprintf("deleting: %v", err)
					}
				}
				return false, "still present"
			})
	})
	t.Cleanup(func() { restorePoolOrphanPolicy(t, e2ePoolName, v1alpha1.OrphanRetain, "1h") })

	// --- 1. Marked. -----------------------------------------------------
	eventually(t, 2*time.Minute, "the reaper to mark the volume Orphaned",
		func(ctx context.Context) (bool, string, error) {
			var current v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &current); err != nil {
				return false, "", err
			}
			c := meta.FindStatusCondition(current.Status.Conditions, orphanReadyType)
			switch {
			case current.Status.Phase != v1alpha1.VolumePhaseOrphaned:
				return false, fmt.Sprintf("phase=%s", current.Status.Phase), nil
			case current.Status.OrphanedAt == nil:
				return false, "phase Orphaned but orphanedAt unset", nil
			case c == nil || c.Reason != orphanReason || c.Status != metav1.ConditionFalse:
				return false, fmt.Sprintf("condition=%+v", c), nil
			case !strings.Contains(c.Message, "kubernetes.io/hostname="+ghost):
				return false, fmt.Sprintf("condition message does not name the identity: %q", c.Message), nil
			}
			return true, "", nil
		})

	// --- 2. Held under Retain (the default). --------------------------
	consistently(t, 30*time.Second, "the mark to hold under orphanPolicy Retain",
		func(ctx context.Context) (bool, string, error) {
			var current v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &current); err != nil {
				return false, "", err
			}
			if current.Status.Phase != v1alpha1.VolumePhaseOrphaned || current.Status.OrphanedAt == nil {
				return false, fmt.Sprintf("phase=%s orphanedAt=%v", current.Status.Phase, current.Status.OrphanedAt), nil
			}
			return true, "", nil
		})

	// --- 3. A requested deletion is HELD under Retain. ----------------
	if err := crClient.Delete(ctx, lv); err != nil {
		t.Fatalf("requesting deletion: %v", err)
	}
	consistently(t, 20*time.Second, "the requested deletion to be held by the finalizer under Retain",
		func(ctx context.Context) (bool, string, error) {
			var current v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &current); err != nil {
				return false, "", err
			}
			if current.DeletionTimestamp.IsZero() {
				return false, "no deletionTimestamp", nil
			}
			held := false
			for _, f := range current.Finalizers {
				held = held || f == orphanFinalizer
			}
			if !held {
				return false, fmt.Sprintf("finalizers=%v", current.Finalizers), nil
			}
			return true, "", nil
		})

	// --- 4. Delete with a short grace: released. ----------------------
	patchPoolOrphanPolicy(t, e2ePoolName, v1alpha1.OrphanDelete, "5s")
	eventually(t, 2*time.Minute, "the reaper to release the requested deletion under Delete",
		func(ctx context.Context) (bool, string, error) {
			var current v1alpha1.LocalVolume
			err := crClient.Get(ctx, types.NamespacedName{Name: name}, &current)
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, "", err
			}
			return false, fmt.Sprintf("phase=%s finalizers=%v", current.Status.Phase, current.Finalizers), nil
		})

	// --- 5. Both events were emitted, both Warning. -------------------
	//
	// POLLED rather than listed once. OrphanReleased is recorded AFTER
	// the finalizer-removal Update that step 4 waits on, and the
	// recorder ships it through client-go's ASYNCHRONOUS broadcaster --
	// so a single List placed here can run before the event reaches the
	// apiserver and fail a correct run, at the cost of a whole rerun of
	// the suite. Two green runs do not make that safe.
	//
	// The TYPE is asserted, not just the reason: both of these are
	// Warning because a vanished node is a fault an operator
	// must see (internal/controller/reaper's EventOrphaned, EventOrphanReleased).
	// NodeReturned is this reaper's one Normal event and this test never
	// reaches it -- the node never comes back.
	pollUntil(t, 30*time.Second, "the Orphaned and OrphanReleased Warning events on the LocalVolume",
		func(ctx context.Context) (bool, string) {
			events, err := clientset.CoreV1().Events("").List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name + ",involvedObject.kind=LocalVolume",
			})
			if err != nil {
				return false, fmt.Sprintf("listing events: %v", err)
			}
			warning := map[string]bool{}
			for _, e := range events.Items {
				if e.Type == corev1.EventTypeWarning {
					warning[e.Reason] = true
				}
			}
			for _, want := range []string{orphanEvent, orphanReleaseEvt} {
				if !warning[want] {
					return false, fmt.Sprintf("no Warning/%s; saw %v", want, typedReasonsOf(events.Items))
				}
			}
			return true, ""
		})
}

// typedReasonsOf renders each event as Type/Reason, so a failure above
// separates an event that never arrived from one recorded Normal.
func typedReasonsOf(events []corev1.Event) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Type+"/"+e.Reason)
	}
	return out
}

// setPoolOrphanPolicy sets a pool's orphanPolicy and orphanGracePeriod
// and READS THEM BACK, for setPoolPolicy's reason: a patch that silently
// did not apply would leave the release step asserting against an
// unknown policy. grace is the CRD's string form ("5s", "1h").
func setPoolOrphanPolicy(name string, policy v1alpha1.OrphanPolicy, grace string) error {
	ctx := context.Background()
	patch := fmt.Sprintf(`{"spec":{"orphanPolicy":%q,"orphanGracePeriod":%q}}`, policy, grace)
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := crClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("patching: %w", err)
	}
	var observed v1alpha1.LocalVolumePool
	if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &observed); err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	if observed.Spec.OrphanPolicy != policy {
		return fmt.Errorf("the patch did not stick: orphanPolicy is %q, want %q", observed.Spec.OrphanPolicy, policy)
	}
	wantGrace, err := time.ParseDuration(grace)
	if err != nil {
		return fmt.Errorf("bad grace %q: %w", grace, err)
	}
	if observed.Spec.OrphanGracePeriod == nil || observed.Spec.OrphanGracePeriod.Duration != wantGrace {
		return fmt.Errorf("the patch did not stick: orphanGracePeriod is %v, want %s -- if it reads nil, "+
			"the cluster is serving a CRD without the field (make e2e-deploy)", observed.Spec.OrphanGracePeriod, grace)
	}
	return nil
}

func patchPoolOrphanPolicy(t *testing.T, name string, policy v1alpha1.OrphanPolicy, grace string) {
	t.Helper()
	if err := setPoolOrphanPolicy(name, policy, grace); err != nil {
		t.Fatalf("setting orphanPolicy on pool %s: %v", name, err)
	}
}

func restorePoolOrphanPolicy(t *testing.T, name string, policy v1alpha1.OrphanPolicy, grace string) {
	t.Helper()
	if err := setPoolOrphanPolicy(name, policy, grace); err != nil {
		t.Errorf("restoring orphanPolicy %s/%s on the SHARED pool %s: %v. Every test in this package "+
			"uses this one pool; left at Delete it changes what the next test sees", policy, grace, name, err)
	}
}
