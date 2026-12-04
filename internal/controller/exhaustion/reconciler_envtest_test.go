// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/exhaustion"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

// TestTimeAddedRoundTripsOnANoScheduleTaint pins the one unverified
// assumption: nothing server-side validates or strips
// Taint.timeAdded, so it must persist on a NoSchedule taint through a
// real apiserver. If this fails, STOP: the dwell anchor has to move to
// an annotation.
func TestTimeAddedRoundTripsOnANoScheduleTaint(t *testing.T) {
	requireEnvtest(t)
	now := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	node := createEnvNode(t, "node-timeadded", "ta-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-timeadded", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "ta-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 96))

	r, _ := newReconciler(t, now)
	reconcileNode(t, r, node.Name)

	got := policy.OurTaint(getNode(t, node.Name))
	if got == nil || got.Effect != corev1.TaintEffectNoSchedule || got.Value != pool.Name {
		t.Fatalf("taint = %+v, want NoSchedule valued %q", got, pool.Name)
	}
	if got.TimeAdded == nil || !got.TimeAdded.Time.Equal(now) {
		t.Fatalf("timeAdded = %v, want %v -- the apiserver did not round-trip it on a NoSchedule taint; "+
			"the dwell anchor is unusable and the taint cannot hold", got.TimeAdded, now)
	}
}

func TestAnUnrelatedTaintSurvivesOurPatch(t *testing.T) {
	requireEnvtest(t)
	foreign := corev1.Taint{Key: "node.kubernetes.io/disk-pressure", Effect: corev1.TaintEffectNoSchedule}
	node := createEnvNode(t, "node-foreign", "fo-"+exhaustiontest.TestNodeID, foreign)
	pool := createEnvPool(t, "pool-foreign", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "fo-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 96))
	r, _ := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	got := getNode(t, node.Name)
	if want := []string{foreign.Key, admissionNotReadyTaint, policy.TaintKey}; !slices.Equal(taintKeys(got), want) || policy.OurTaint(got) == nil {
		t.Fatalf("taints = %+v, want %v -- the foreign taints FIRST, in their order, and ours after them "+
			"(catches: replacing the list, or reordering it)", got.Spec.Taints, want)
	}

	// A taint written AFTER ours must not move: our taint is replaced in
	// PLACE, not dropped and re-appended (catches: appending at the end).
	got.Spec.Taints = append(got.Spec.Taints, corev1.Taint{Key: "node.kubernetes.io/memory-pressure", Effect: corev1.TaintEffectNoSchedule})
	if err := envClient.Update(envtestCtx, got); err != nil {
		t.Fatal(err)
	}
	var current v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Exhaustion.OutOfSpacePolicy = v1alpha1.OutOfSpaceNoExecute
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	got = getNode(t, node.Name)
	want := []string{foreign.Key, admissionNotReadyTaint, policy.TaintKey, "node.kubernetes.io/memory-pressure"}
	if !slices.Equal(taintKeys(got), want) {
		t.Fatalf("after the effect change taints = %+v, want %v (catches: appending our taint at the end instead of replacing it in place)",
			got.Spec.Taints, want)
	}

	// Remove ours (Disabled) and the foreign ones must still be there, in
	// their order.
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Exhaustion.OutOfSpacePolicy = v1alpha1.OutOfSpaceDisabled
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	got = getNode(t, node.Name)
	if want := []string{foreign.Key, admissionNotReadyTaint, "node.kubernetes.io/memory-pressure"}; !slices.Equal(taintKeys(got), want) {
		t.Fatalf("after removal taints = %+v, want %v", got.Spec.Taints, want)
	}
}

// TestAConcurrentTaintWriteConflictsInsteadOfBeingClobbered is the optimistic lock
// measured: an interceptor performs a lifecycle-controller-style taint
// write between our read and our patch. With the optimistic lock the
// patch fails Conflict and the foreign taint survives; WITHOUT it (the
// recorded mutation) the patch succeeds and the foreign taint is gone.
func TestAConcurrentTaintWriteConflictsInsteadOfBeingClobbered(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-race", "ra-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-race", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "ra-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 96))

	raced := false
	racing := interceptor.NewClient(envWatchClient(t), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if n, ok := obj.(*corev1.Node); ok && !raced {
				raced = true
				var fresh corev1.Node
				if err := envClient.Get(ctx, client.ObjectKey{Name: n.Name}, &fresh); err != nil {
					return err
				}
				fresh.Spec.Taints = append(fresh.Spec.Taints, corev1.Taint{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoExecute})
				if err := envClient.Update(ctx, &fresh); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	recorder := record.NewFakeRecorder(64)
	r := &Reconciler{Client: racing, APIReader: envClient, Recorder: recorder, Now: time.Now}
	_, err := r.Reconcile(envtestCtx, reconcile.Request{NamespacedName: client.ObjectKey{Name: node.Name}})
	if !apierrors.IsConflict(errors.Unwrap(err)) && !apierrors.IsConflict(err) {
		t.Fatalf("Reconcile error = %v, want a Conflict (catches: a merge patch without the optimistic lock, which silently drops the concurrent taint)", err)
	}
	got := getNode(t, node.Name)
	if want := []string{admissionNotReadyTaint, "node.kubernetes.io/unreachable"}; !slices.Equal(taintKeys(got), want) {
		t.Fatalf("taints after the conflict = %+v, want %v -- only the concurrent writer's, ours never landed", got.Spec.Taints, want)
	}
	// Events are emitted only after the write lands (Reconcile step 6):
	// a Conflict on the patch must mean NO "Warning OutOfSpaceTainted"
	// was recorded, or the event would announce a taint that never
	// landed on the Node.
	if recorded(recorder, "Warning "+policy.EventOutOfSpaceTainted) {
		t.Fatal("OutOfSpaceTainted recorded on the Conflict pass, before the write it describes ever landed")
	}
	// The retry lands both.
	reconcileNode(t, r, node.Name)
	got = getNode(t, node.Name)
	if want := []string{admissionNotReadyTaint, "node.kubernetes.io/unreachable", policy.TaintKey}; !slices.Equal(taintKeys(got), want) || policy.OurTaint(got) == nil {
		t.Fatalf("taints after the retry = %+v, want %v", got.Spec.Taints, want)
	}
}

func TestHoldThenDwellThenRemove(t *testing.T) {
	requireEnvtest(t)
	t0 := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	node := createEnvNode(t, "node-dwell", "dw-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-dwell", noSchedule(95, 85, 300))
	id := "dw-" + exhaustiontest.TestNodeID
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 96))
	r, recorder := newReconciler(t, t0)
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("not tainted at 96%")
	}
	drain(recorder)

	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 90)) // holding
	r.Now = func() time.Time { return t0.Add(time.Hour) }
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("removed while a pool holds (90% is inside the 85-95 band)")
	}

	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 80)) // releases
	r.Now = func() time.Time { return t0.Add(299 * time.Second) }
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("removed inside the dwell")
	}
	r.Now = func() time.Time { return t0.Add(300 * time.Second) }
	reconcileNode(t, r, node.Name)
	if got := policy.OurTaint(getNode(t, node.Name)); got != nil {
		t.Fatalf("still tainted after the dwell elapsed: %+v", got)
	}
	if !recorded(recorder, "Normal "+policy.EventOutOfSpaceTaintRemoved) {
		t.Fatal("no OutOfSpaceTaintRemoved event")
	}
}

func TestDisabledRemovesInsideTheDwell(t *testing.T) {
	requireEnvtest(t)
	t0 := time.Now()
	node := createEnvNode(t, "node-disabled", "di-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-disabled", noSchedule(95, 85, 3600))
	publishStatus(t, node.Name, "di-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 99))
	r, _ := newReconciler(t, t0)
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("not tainted")
	}
	var current v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Exhaustion.OutOfSpacePolicy = v1alpha1.OutOfSpaceDisabled
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatal(err)
	}
	r.Now = func() time.Time { return t0.Add(time.Second) }
	reconcileNode(t, r, node.Name)
	if got := policy.OurTaint(getNode(t, node.Name)); got != nil {
		t.Fatalf("Disabled did not remove the taint at once: %+v", got)
	}
}

func TestAnEffectChangeKeepsTimeAdded(t *testing.T) {
	requireEnvtest(t)
	t0 := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	node := createEnvNode(t, "node-effect", "ef-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-effect", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "ef-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 96))
	r, _ := newReconciler(t, t0)
	reconcileNode(t, r, node.Name)

	var current v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Exhaustion.OutOfSpacePolicy = v1alpha1.OutOfSpaceNoExecute
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatal(err)
	}
	r.Now = func() time.Time { return t0.Add(time.Minute) }
	reconcileNode(t, r, node.Name)
	got := policy.OurTaint(getNode(t, node.Name))
	if got == nil || got.Effect != corev1.TaintEffectNoExecute {
		t.Fatalf("taint = %+v, want NoExecute", got)
	}
	if got.TimeAdded == nil || !got.TimeAdded.Time.Equal(t0) {
		t.Fatalf("timeAdded = %v, want the original %v (catches: restamping on Replace)", got.TimeAdded, t0)
	}
}

func TestScaleDownAnnotationFollowsVolumesAndRespectsForeignProtection(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-label", "la-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-label", nil)
	r, _ := newReconciler(t, time.Now())

	reconcileNode(t, r, node.Name)
	const key = "cluster-autoscaler.kubernetes.io/scale-down-disabled"
	if _, ok := getNode(t, node.Name).Annotations[key]; ok {
		t.Fatal("protected a node with no volumes")
	}

	lv := exhaustiontest.ReadyVolume("pvc-label", pool.Name, 1<<30, 0)
	lv.Spec.NodeID = "la-" + exhaustiontest.TestNodeID
	createEnvVolume(t, lv)
	reconcileNode(t, r, node.Name)
	got := getNode(t, node.Name)
	if got.Annotations[key] != "true" || got.Annotations[policy.AnnotationScaleDownDisabledBy] != policy.ScaleDownDisabledByValue {
		t.Fatalf("annotations %v, want autoscaler protection and its ownership marker", got.Annotations)
	}

	if err := envClient.Delete(envtestCtx, lv); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	got = getNode(t, node.Name)
	if _, ok := got.Annotations[key]; ok {
		t.Fatalf("protection kept after the last volume left: %v", got.Annotations)
	}
	if _, ok := got.Annotations[policy.AnnotationScaleDownDisabledBy]; ok {
		t.Fatalf("annotation kept: %v", got.Annotations)
	}

	// A driver-owned legacy label can coexist with independently managed protection.
	const legacyOwner = "localvolume.k8s.maxf.dev/scale-down-disabled-by"
	got.Labels[key] = "true"
	got.Annotations = map[string]string{key: "true", legacyOwner: policy.ScaleDownDisabledByValue}
	if err := envClient.Update(envtestCtx, got); err != nil {
		t.Fatal(err)
	}
	createEnvVolume(t, lv)
	reconcileNode(t, r, node.Name)
	got = getNode(t, node.Name)
	if _, ok := got.Annotations[policy.AnnotationScaleDownDisabledBy]; ok {
		t.Fatal("claimed ownership of an annotation someone else set")
	}
	if got.Labels[key] != "" || got.Annotations[legacyOwner] != "" {
		t.Fatal("left driver-owned legacy metadata on the node")
	}
	if err := envClient.Delete(envtestCtx, lv); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	if getNode(t, node.Name).Annotations[key] != "true" {
		t.Fatal("removed an operator's autoscaler protection")
	}
}

func TestAnAbsentLocalVolumeNodeKeepsAStandingTaint(t *testing.T) {
	requireEnvtest(t)
	added := time.Now().Add(-time.Hour)
	node := createEnvNode(t, "node-nostatus", "ns-"+exhaustiontest.TestNodeID, *exhaustiontest.OurTaint(policy.TaintKey, corev1.TaintEffectNoSchedule, "gone", added))
	createEnvPool(t, "pool-nostatus", noSchedule(95, 85, 1))
	r, _ := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("a standing taint was lifted with no LocalVolumeNode to say the pool has room")
	}
}

// A status the agent has stopped refreshing, or has created but not yet
// written, is no more evidence than an absent one.
func TestAStaleLocalVolumeNodeWithNoPoolKeepsAStandingTaint(t *testing.T) {
	requireEnvtest(t)
	now := time.Now()
	for _, tc := range []struct {
		name       string
		observedAt metav1.Time
	}{
		{"stale", metav1.NewTime(now.Add(-10 * time.Minute))},
		{"never-written", metav1.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.name + "-" + exhaustiontest.TestNodeID
			node := createEnvNode(t, "node-"+tc.name, id,
				*exhaustiontest.OurTaint(policy.TaintKey, corev1.TaintEffectNoSchedule, "gone", now.Add(-time.Hour)))
			setObservedAt(t, publishStatus(t, node.Name, id), tc.observedAt)
			r, _ := newReconciler(t, now)
			reconcileNode(t, r, node.Name)
			if policy.OurTaint(getNode(t, node.Name)) == nil {
				t.Fatal("a standing taint was lifted on a LocalVolumeNode no agent is refreshing")
			}

			// The limit is the one the controller is configured with. Only the
			// stale status is within this longer one.
			r.NodeStatusMaxAge = time.Hour
			reconcileNode(t, r, node.Name)
			if kept := policy.OurTaint(getNode(t, node.Name)) != nil; kept != tc.observedAt.IsZero() {
				t.Fatalf("taint kept = %v with a one-hour limit and observedAt %v", kept, tc.observedAt)
			}
		})
	}
}

// The annotation follows the volumes on the node, the taint follows the
// pools: a pool that moves away with its volumes still on disk gives up
// the taint and leaves the node protected.
func TestAPoolThatStopsSelectingTheNodeReleasesOnlyTheTaint(t *testing.T) {
	requireEnvtest(t)
	foreign := corev1.Taint{Key: "node.kubernetes.io/disk-pressure", Effect: corev1.TaintEffectNoSchedule}
	id := "mo-" + exhaustiontest.TestNodeID
	node := createEnvNode(t, "node-moved", id, foreign)
	pool := createEnvPool(t, "pool-moved", noSchedule(95, 85, 3600))
	lv := exhaustiontest.ReadyVolume("pvc-moved", pool.Name, 1<<30, 0)
	lv.Spec.NodeID = id
	createEnvVolume(t, lv)
	publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 97))
	r, recorder := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("not tainted at 97%")
	}
	drain(recorder)

	selectOtherNodes(t, pool.Name)
	publishStatus(t, node.Name, id)
	reconcileNode(t, r, node.Name)
	got := getNode(t, node.Name)
	if want := []string{foreign.Key, admissionNotReadyTaint}; !slices.Equal(taintKeys(got), want) {
		t.Fatalf("taints = %+v, want %v: ours gone, the others untouched", got.Spec.Taints, want)
	}
	if got.Annotations[policy.AnnotationScaleDownDisabled] != "true" {
		t.Fatalf("annotations = %v: scale-down protection went with the taint while a volume is still on the node", got.Annotations)
	}
	var removed string
	for _, e := range drainEvents(recorder) {
		if strings.HasPrefix(e, "Normal "+policy.EventOutOfSpaceTaintRemoved) {
			removed = e
		}
	}
	if !strings.Contains(removed, "no pool") || strings.Contains(removed, "lowWaterPercent") {
		t.Fatalf("removal event = %q, want the reason to be that no pool on the node taints, not a measurement", removed)
	}
}

func TestOnlyATaintEnabledPoolHoldsTheTaintWhenUnmeasured(t *testing.T) {
	requireEnvtest(t)
	t0 := time.Now()
	for _, tc := range []struct {
		name   string
		policy v1alpha1.OutOfSpacePolicy
		listed bool // the agent's status lists the unmeasured pool
		held   bool
	}{
		{"disabled", v1alpha1.OutOfSpaceDisabled, true, false},
		{"tainting", v1alpha1.OutOfSpaceNoSchedule, true, true},
		{"tainting-unlisted", v1alpha1.OutOfSpaceNoSchedule, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "un-" + tc.name
			node := createEnvNode(t, "node-unmeasured-"+tc.name, id)
			full := createEnvPool(t, "pool-measured-"+tc.name, noSchedule(95, 85, 300))
			publishStatus(t, node.Name, id, poolStatusAt(full.Name, 97))
			r, _ := newReconciler(t, t0)
			reconcileNode(t, r, node.Name)
			if policy.OurTaint(getNode(t, node.Name)) == nil {
				t.Fatal("not tainted at 97%")
			}

			exhaustion := noSchedule(95, 85, 300)
			exhaustion.OutOfSpacePolicy = tc.policy
			unmeasured := createEnvPool(t, "pool-unmeasured-"+tc.name, exhaustion)
			statuses := []v1alpha1.PoolStatus{poolStatusAt(full.Name, 5)}
			if tc.listed {
				statuses = append(statuses, v1alpha1.PoolStatus{Name: unmeasured.Name, Path: "/missing"})
			}
			publishStatus(t, node.Name, id, statuses...)
			r.Now = func() time.Time { return t0.Add(time.Hour) }
			reconcileNode(t, r, node.Name)
			if held := policy.OurTaint(getNode(t, node.Name)) != nil; held != tc.held {
				t.Fatalf("taint held = %v, want %v, with the other pool at 5%% and the dwell elapsed", held, tc.held)
			}
		})
	}
}

func TestAManuallyRemovedTaintIsReapplied(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-manual", "ma-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-manual", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "ma-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 97))
	r, _ := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	got := getNode(t, node.Name)
	got.Spec.Taints = nil
	if err := envClient.Update(envtestCtx, got); err != nil {
		t.Fatal(err)
	}
	reconcileNode(t, r, node.Name)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("not re-applied after a manual removal while the pool still demands")
	}
}

// TestNothingChangedMeansNoWrite: a second pass on an unchanged node
// leaves the resourceVersion alone -- the write every minute per node
// that the optimistic lock forbids.
func TestNothingChangedMeansNoWrite(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-nowrite", "nw-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-nowrite", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "nw-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 97))
	r, _ := newReconciler(t, time.Now())
	reconcileNode(t, r, node.Name)
	before := getNode(t, node.Name).ResourceVersion
	reconcileNode(t, r, node.Name)
	if after := getNode(t, node.Name).ResourceVersion; after != before {
		t.Fatalf("resourceVersion moved %s -> %s on a pass that changed nothing (catches: rebuilding the taint list in a different order, or restamping timeAdded)", before, after)
	}
}

// admissionNotReadyTaint is the taint the apiserver's own
// TaintNodesByCondition admission plugin stamps on every Node at Create.
// It is in the apiserver's default-enabled plugin list and envtest
// disables only ServiceAccount, so every Node these cases create carries
// it after the Node's own taints.
const admissionNotReadyTaint = "node.kubernetes.io/not-ready"

// taintKeys is the node's taint keys in list order -- what the ordering
// assertions compare, since a taint's value and timeAdded are asserted
// separately.
func taintKeys(node *corev1.Node) []string {
	keys := make([]string, 0, len(node.Spec.Taints))
	for _, taint := range node.Spec.Taints {
		keys = append(keys, taint.Key)
	}
	return keys
}

// envWatchClient is the harness's client rebuilt as a client.WithWatch,
// which is what interceptor.NewClient wraps; envClient is a plain
// client.Client and cannot be passed to it.
func envWatchClient(t *testing.T) client.WithWatch {
	t.Helper()
	c, err := client.NewWithWatch(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		t.Fatalf("building a WithWatch client: %v", err)
	}
	return c
}

func drain(recorder *record.FakeRecorder) {
	for {
		select {
		case <-recorder.Events:
		default:
			return
		}
	}
}

// recorded reports whether a FakeRecorder event line starts with prefix
// ("Warning PoolNearFull …"), draining what it reads.
func recorded(recorder *record.FakeRecorder, prefix string) bool {
	for {
		select {
		case e := <-recorder.Events:
			if len(e) >= len(prefix) && e[:len(prefix)] == prefix {
				return true
			}
		default:
			return false
		}
	}
}

// shiftableClock is a real clock plus an offset the test can advance,
// for a running manager whose reconciler must see a dwell elapse.
type shiftableClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *shiftableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *shiftableClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += d
}

// startManager runs a real manager with the reconciler registered:
// SkipNameValidation because controller names
// are process-global, BindAddress "0" so no port collides. The
// manager's SyncPeriod is the default ten hours, so inside a 20s window
// only a WATCH can drive a transition.
func startManager(t *testing.T, now func() time.Time, reconciled func(string)) *Reconciler {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(envCfg, ctrl.Options{
		Scheme:         envScheme,
		LeaderElection: false,
		Metrics:        metricsserver.Options{BindAddress: "0"},
		Controller:     config.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatalf("creating manager: %v", err)
	}
	r := &Reconciler{
		Client:     mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		Recorder:   mgr.GetEventRecorderFor("exhaustion-test"),
		Now:        now,
		reconciled: reconciled,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatalf("SetupWithManager: %v", err)
	}
	ctx, cancel := context.WithCancel(envtestCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = mgr.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return r
}

func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestTheLocalVolumeNodeWatchDrivesTheTaintWithoutAResync: the agent's
// status write applies the taint and, after the dwell, removes it. With
// the LocalVolumeNode watch removed this test must FAIL.
func TestTheLocalVolumeNodeWatchDrivesTheTaintWithoutAResync(t *testing.T) {
	requireEnvtest(t)
	clock := &shiftableClock{}
	node := createEnvNode(t, "node-mgr-lvn", "ml-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-mgr-lvn", noSchedule(95, 85, 300))
	startManager(t, clock.Now, nil)
	time.Sleep(time.Second)
	if policy.OurTaint(getNode(t, node.Name)) != nil {
		t.Fatal("tainted with no status")
	}

	publishStatus(t, node.Name, "ml-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 97))
	waitFor(t, "the LocalVolumeNode write to apply the taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) != nil })

	publishStatus(t, node.Name, "ml-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 50))
	time.Sleep(time.Second)
	if policy.OurTaint(getNode(t, node.Name)) == nil {
		t.Fatal("removed inside the dwell")
	}
	clock.Advance(10 * time.Minute)
	publishStatus(t, node.Name, "ml-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 50)) // the next agent write
	waitFor(t, "the dwell to elapse and the taint to go", func() bool { return policy.OurTaint(getNode(t, node.Name)) == nil })
}

// TestTheNodeWatchReappliesAManuallyRemovedTaint: an admin strips the
// taint; the Node UPDATE (taints changed) reaches the reconciler and
// re-applies it while the pool still demands.
func TestTheNodeWatchReappliesAManuallyRemovedTaint(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-mgr-node", "mn-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-mgr-node", noSchedule(95, 85, 300))
	publishStatus(t, node.Name, "mn-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 97))
	startManager(t, time.Now, nil)
	waitFor(t, "the initial taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) != nil })

	current := getNode(t, node.Name)
	current.Spec.Taints = nil
	if err := envClient.Update(envtestCtx, current); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the Node UPDATE to re-apply the taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) != nil })
}

// Volume creation and deletion reach the Node even without agent status updates.
func TestTheLocalVolumeWatchTogglesScaleDownProtection(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-mgr-lv", "mv-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-mgr-lv", nil)
	startManager(t, time.Now, nil)

	lv := exhaustiontest.ReadyVolume("pvc-mgr-lv", pool.Name, 1<<30, 0)
	lv.Spec.NodeID = "mv-" + exhaustiontest.TestNodeID
	createEnvVolume(t, lv)
	waitFor(t, "the LocalVolume CREATE to protect the node", func() bool {
		return getNode(t, node.Name).Annotations[policy.AnnotationScaleDownDisabled] == "true"
	})
	current := getNode(t, node.Name)
	delete(current.Annotations, policy.AnnotationScaleDownDisabled)
	if err := envClient.Update(envtestCtx, current); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the Node UPDATE to restore protection", func() bool {
		return getNode(t, node.Name).Annotations[policy.AnnotationScaleDownDisabled] == "true"
	})
	if err := envClient.Delete(envtestCtx, lv); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the LocalVolume DELETE to remove protection", func() bool {
		_, ok := getNode(t, node.Name).Annotations[policy.AnnotationScaleDownDisabled]
		return !ok
	})
}

// TestThePoolWatchRemovesTheTaintOnDisabled: the remedy lands on the
// POOL. With the pool watch removed this test must FAIL.
func TestThePoolWatchRemovesTheTaintOnDisabled(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-mgr-pool", "mp-"+exhaustiontest.TestNodeID)
	pool := createEnvPool(t, "pool-mgr-pool", noSchedule(95, 85, 3600))
	publishStatus(t, node.Name, "mp-"+exhaustiontest.TestNodeID, poolStatusAt(pool.Name, 97))
	startManager(t, time.Now, nil)
	waitFor(t, "the initial taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) != nil })

	var current v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pool.Name}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Exhaustion.OutOfSpacePolicy = v1alpha1.OutOfSpaceDisabled
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the pool UPDATE to remove the taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) == nil })
}

// Every way the last pool can leave a node reaches the reconciler, in
// the first three cases with the agent's status still listing the pool:
// a DaemonSet that selects the same label as the pool takes the agent
// away with it, and no status without the pool is ever written.
func TestTheLastPoolLeavingRemovesTheTaint(t *testing.T) {
	requireEnvtest(t)
	const poolLabel = "example.com/storage"
	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, node *corev1.Node, pool *v1alpha1.LocalVolumePool, nodeID string)
	}{
		{"selector-changed", func(t *testing.T, _ *corev1.Node, pool *v1alpha1.LocalVolumePool, _ string) {
			selectOtherNodes(t, pool.Name)
		}},
		{"node-relabelled", func(t *testing.T, node *corev1.Node, _ *v1alpha1.LocalVolumePool, _ string) {
			current := getNode(t, node.Name)
			delete(current.Labels, poolLabel)
			if err := envClient.Update(envtestCtx, current); err != nil {
				t.Fatal(err)
			}
		}},
		{"pool-deleted", func(t *testing.T, _ *corev1.Node, pool *v1alpha1.LocalVolumePool, _ string) {
			if err := envClient.Delete(envtestCtx, pool); err != nil {
				t.Fatal(err)
			}
		}},
		{"agent-resumes-without-pools", func(t *testing.T, node *corev1.Node, pool *v1alpha1.LocalVolumePool, nodeID string) {
			lvn := publishStatus(t, node.Name, nodeID, poolStatusAt(pool.Name, 97))
			setObservedAt(t, lvn, metav1.NewTime(time.Now().Add(-10*time.Minute)))
			time.Sleep(time.Second)
			if err := envClient.Delete(envtestCtx, pool); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			if policy.OurTaint(getNode(t, node.Name)) == nil {
				t.Fatal("removed while the agent's status was stale")
			}
			publishStatus(t, node.Name, nodeID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "last-" + tc.name
			node := createEnvNode(t, "node-last-"+tc.name, id)
			current := getNode(t, node.Name)
			current.Labels[poolLabel] = "yes"
			if err := envClient.Update(envtestCtx, current); err != nil {
				t.Fatal(err)
			}
			pool := exhaustiontest.TestPool("pool-last-"+tc.name, noSchedule(95, 85, 3600))
			pool.Spec.NodeSelector = map[string]string{poolLabel: "yes"}
			if err := envClient.Create(envtestCtx, pool); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = envClient.Delete(context.Background(), pool) })
			publishStatus(t, node.Name, id, poolStatusAt(pool.Name, 97))
			startManager(t, time.Now, nil)
			waitFor(t, "the initial taint", func() bool { return policy.OurTaint(getNode(t, node.Name)) != nil })

			tc.leave(t, node, pool, id)
			waitFor(t, "the taint to go with the last pool", func() bool { return policy.OurTaint(getNode(t, node.Name)) == nil })
		})
	}
}

// TestAHeartbeatDoesNotReconcile: a Node status write that changes no
// label, taint or annotation must not enqueue -- the reaper's precedent
// and the node-keyed design. The wrong implementation is For(Node)
// without the predicate, or predicate.Funcs with the wrong method set.
func TestAHeartbeatDoesNotReconcile(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-mgr-beat", "mb-"+exhaustiontest.TestNodeID)
	var mu sync.Mutex
	count := 0
	startManager(t, time.Now, func(name string) {
		if name == node.Name {
			mu.Lock()
			count++
			mu.Unlock()
		}
	})
	// Signalled, not slept for: a fixed
	// sleep here would race a slow apiserver, landing the Create event's
	// own reconcile AFTER the sleep and reading a false zero baseline.
	waitFor(t, "the Create event's reconcile", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return count > 0
	})
	mu.Lock()
	before := count
	mu.Unlock()
	if before == 0 {
		// waitFor above already guarantees this; the check stays as an
		// explicit, self-documenting assertion of what it catches: a
		// predicate.Funcs whose CreateFunc returns false while
		// UpdateFunc is right -- the Node would never reconcile on
		// Create, and the heartbeat assertion below would then compare
		// two zero counts and pass vacuously.
		t.Fatal("the Node CREATE event never reconciled the node inside 2s; the heartbeat assertion below would be vacuous")
	}

	current := getNode(t, node.Name)
	current.Status.Conditions = append(current.Status.Conditions, corev1.NodeCondition{
		Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.Now()})
	if err := envClient.Status().Update(envtestCtx, current); err != nil {
		t.Fatal(err)
	}
	// A fixed window for a NEGATIVE assertion cuts both ways: too short
	// and a slow apiserver could land the heartbeat's own (wrongly
	// triggered) reconcile AFTER this sleep returns, reading a false
	// PASS; too generous and it could instead catch a genuinely slow
	// Create-event pass straggling in from above, misattributed to the
	// heartbeat as a false FAIL. 2s is margin measured on this hardware,
	// not a correctness guarantee.
	time.Sleep(2 * time.Second)
	mu.Lock()
	after := count
	mu.Unlock()
	if after != before {
		t.Fatalf("a Node status heartbeat reconciled the node (%d -> %d passes)", before, after)
	}

	// And a label change DOES.
	current = getNode(t, node.Name)
	current.Labels["example.com/relabelled"] = "yes"
	if err := envClient.Update(envtestCtx, current); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a label change to reconcile", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return count > after
	})
}

// TestAPoolAbsentFromAPassDropsItsTrackerKeys is the other
// half. The tracker's pool keys hang off the NODE, so a pool that
// leaves status.pools -- an agent that no longer selects it, or a
// LocalVolumePool that was deleted -- must take its held level with it.
func TestAPoolAbsentFromAPassDropsItsTrackerKeys(t *testing.T) {
	requireEnvtest(t)
	node := createEnvNode(t, "node-forget", "fg-"+exhaustiontest.TestNodeID)
	p1 := createEnvPool(t, "pool-forget-1", noSchedule(95, 85, 300))
	p2 := createEnvPool(t, "pool-forget-2", noSchedule(95, 85, 300))
	id := "fg-" + exhaustiontest.TestNodeID
	r, recorder := newReconciler(t, time.Now())

	publishStatus(t, node.Name, id, poolStatusAt(p1.Name, 96), poolStatusAt(p2.Name, 91))
	reconcileNode(t, r, node.Name)
	if n := countPoolNearFull(drainEvents(recorder), p2.Name); n != 2 {
		t.Fatalf("the first pass emitted %d PoolNearFull naming %s, want 2 (the Node's and the LocalVolumeNode's)", n, p2.Name)
	}

	// p2 leaves the published status. Nothing is emitted for it; its
	// tracker keys must be dropped here.
	publishStatus(t, node.Name, id, poolStatusAt(p1.Name, 96))
	reconcileNode(t, r, node.Name)
	drain(recorder)

	// p2 returns at the SAME 91%, so only a dropped key can produce a rise.
	publishStatus(t, node.Name, id, poolStatusAt(p1.Name, 96), poolStatusAt(p2.Name, 91))
	reconcileNode(t, r, node.Name)
	if n := countPoolNearFull(drainEvents(recorder), p2.Name); n != 2 {
		t.Fatalf("%s returned at the level it left and got %d PoolNearFull, want 2 -- its tracker keys were not "+
			"dropped while it was absent from the pass", p2.Name, n)
	}
}

// drainEvents empties the FakeRecorder and returns what it held.
// FakeRecorder.Event is a BLOCKING send on a 64-entry channel, so a
// case that reconciles several times must drain between passes or the
// reconciler deadlocks inside Recorder.Event.
func drainEvents(recorder *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// countPoolNearFull is how many of the drained lines are Warning
// PoolNearFull events about pool. poolMessage opens with "pool <name>
// at <percent>% (<axis>)", which is where the name is matched; the
// reason prefix keeps the taint's own "pool %s at %d%%" clause out.
func countPoolNearFull(events []string, pool string) int {
	count := 0
	for _, e := range events {
		if strings.HasPrefix(e, "Warning "+policy.EventPoolNearFull+" ") && strings.Contains(e, "pool "+pool+" at ") {
			count++
		}
	}
	return count
}
