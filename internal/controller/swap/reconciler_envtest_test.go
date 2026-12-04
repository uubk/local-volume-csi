// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
	policy "github.com/uubk/local-volume-csi/internal/policy/swap"
	"github.com/uubk/local-volume-csi/internal/policy/swap/swaptest"
)

// requestFor uses the name shared by the LocalVolume and its PV.
func requestFor(volume *v1alpha1.LocalVolume) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKey{Name: volume.Name}}
}

// mustGet reads the LocalVolume directly from the API server.
func mustGet(t *testing.T, name string) *v1alpha1.LocalVolume {
	t.Helper()
	var volume v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); err != nil {
		t.Fatalf("reading LocalVolume %s: %v", name, err)
	}
	return &volume
}

// ensureNamespace creates ns if absent. Every fixture claim in this
// package lives in swaptest.ClaimNamespace, and a real
// apiserver -- unlike the fake client -- refuses to create an object in a
// namespace that does not exist, as
// internal/controller/grow/envtest_test.go's own createNamespace already
// measured.
func ensureNamespace(t *testing.T, ns string) {
	t.Helper()
	err := envClient.Create(envtestCtx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating namespace %s: %v", ns, err)
	}
}

// mustCreateStorageClass creates a StorageClass named name with the given
// reclaim policy and registers its cleanup. The capture pass resolves
// the replacement PV's reclaim policy from the class the captured claim
// names, so every envtest case that reaches capture without
// hitting policy.RefusalNoStorageClass needs one of these to exist first.
func mustCreateStorageClass(t *testing.T, name string, reclaimPolicy corev1.PersistentVolumeReclaimPolicy) {
	t.Helper()
	provisioner := "localvolume.k8s.maxf.dev"
	sc := &storagev1.StorageClass{
		ObjectMeta:    metav1.ObjectMeta{Name: name},
		Provisioner:   provisioner,
		ReclaimPolicy: &reclaimPolicy,
	}
	if err := envClient.Create(envtestCtx, sc); err != nil {
		t.Fatalf("creating StorageClass %s: %v", name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, sc) })
}

// mustCreateVolume creates volume with an empty status, then writes its intended
// status through the status subresource: a plain Create never persists status
// against a real apiserver.
func mustCreateVolume(t *testing.T, volume *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	status := volume.Status
	bare := volume.DeepCopy()
	bare.Status = v1alpha1.LocalVolumeStatus{}
	if err := envClient.Create(envtestCtx, bare); err != nil {
		t.Fatalf("creating LocalVolume %s: %v", volume.Name, err)
	}
	bare.Status = status
	if err := envClient.Status().Update(envtestCtx, bare); err != nil {
		t.Fatalf("writing status for LocalVolume %s: %v", volume.Name, err)
	}
	return bare
}

// mustCreatePV creates pv, unmodified: swaptest.LegacyPV
// already sets every field a legacy PV needs, including the trigger
// annotation, so no status subresource dance is needed here -- unlike
// LocalVolume, PersistentVolume has no status this package writes.
func mustCreatePV(t *testing.T, pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	t.Helper()
	if err := envClient.Create(envtestCtx, pv); err != nil {
		t.Fatalf("creating PersistentVolume %s: %v", pv.Name, err)
	}
	return pv
}

// mustCreateBoundClaim creates a claim bound to pvName in ns, then writes its Bound
// status through the status subresource, so the object handed to the reconciler
// actually looks like a bound PVC rather than one still waiting for the binder. An
// empty pvName leaves it as that.
func mustCreateBoundClaim(t *testing.T, ns, name, pvName, className string, labels map[string]string) *corev1.PersistentVolumeClaim {
	t.Helper()
	claim := swaptest.BoundClaim(ns, name, pvName)
	claim.Labels = labels
	claim.Spec.StorageClassName = &className
	if err := envClient.Create(envtestCtx, claim); err != nil {
		t.Fatalf("creating PersistentVolumeClaim %s/%s: %v", ns, name, err)
	}
	if pvName == "" {
		return claim
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := envClient.Status().Update(envtestCtx, claim); err != nil {
		t.Fatalf("writing status for PersistentVolumeClaim %s/%s: %v", ns, name, err)
	}
	return claim
}

func newTestReconciler() (*Reconciler, *record.FakeRecorder) {
	rec := record.NewFakeRecorder(32)
	return &Reconciler{
		Client:    envClient,
		APIReader: envClient,
		Recorder:  rec,
	}, rec
}

// capturedEvent is one call recorded by capturingRecorder, naming WHICH
// object it was recorded against.
type capturedEvent struct {
	targetKind, targetName, eventtype, reason, message string
}

// capturingRecorder records the target object's kind and name alongside each event.
// record.FakeRecorder captures only the formatted string, which cannot tell a
// refusal evented on the PersistentVolume from one evented on the LocalVolume.
type capturingRecorder struct {
	events []capturedEvent
}

func (c *capturingRecorder) Event(object runtime.Object, eventtype, reason, message string) {
	kind, name := "unknown", ""
	switch o := object.(type) {
	case *corev1.PersistentVolume:
		kind, name = "PersistentVolume", o.Name
	case *v1alpha1.LocalVolume:
		kind, name = "LocalVolume", o.Name
	}
	c.events = append(c.events, capturedEvent{
		targetKind: kind, targetName: name, eventtype: eventtype, reason: reason, message: message,
	})
}

func (c *capturingRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
	c.Event(object, eventtype, reason, fmt.Sprintf(messageFmt, args...))
}

func (c *capturingRecorder) AnnotatedEventf(
	object runtime.Object, _ map[string]string, eventtype, reason, messageFmt string, args ...interface{},
) {
	c.Eventf(object, eventtype, reason, messageFmt, args...)
}

// onKind returns the first recorded event matching kind and reason, or
// nil.
func (c *capturingRecorder) onKind(kind, reason string) *capturedEvent {
	for i := range c.events {
		if c.events[i].targetKind == kind && c.events[i].reason == reason {
			return &c.events[i]
		}
	}
	return nil
}

func newCapturingReconciler() (*Reconciler, *capturingRecorder) {
	rec := &capturingRecorder{}
	return &Reconciler{Client: envClient, APIReader: envClient, Recorder: rec}, rec
}

// TestCaptureRecordsTheClaimBeforeAnythingIsDeleted is the property the
// whole crash-recovery argument rests on: after the capture pass and
// before any destructive step, spec.swap must hold everything needed to
// rebuild the tenant's PVC. If it does not, a crash between deleting the
// PVC and creating the replacement leaves an operator doing forensics
// against a deleted PV -- the exact failure the precondition exists to prevent.
func TestCaptureRecordsTheClaimBeforeAnythingIsDeleted(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)

	name := "capture-records"
	className := "swap-capture-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	captured := mustCreateBoundClaim(t, ns, claimName, pv.Name, className, map[string]string{"app": "postgres"})

	r, _ := newTestReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("capture pass: %v", err)
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap == nil || read.Spec.Swap.Claim == nil {
		t.Fatalf("capture recorded no claim snapshot: %+v", read.Spec.Swap)
	}
	if got := read.Spec.Swap.Claim.Labels["app"]; got != "postgres" {
		t.Errorf("captured claim label app = %q, want %q", got, "postgres")
	}
	if got := read.Spec.Swap.Claim.UID; got != string(captured.UID) {
		t.Errorf("captured claim uid = %q, want %q; step 3a's Delete precondition has nothing "+
			"else to tell this claim from one recreated under its name", got, captured.UID)
	}
	if read.Spec.Swap.FormerPVUID == "" {
		t.Error("capture recorded no former PV UID; step 3b's Delete precondition has nothing to key on, so it would delete whatever object holds the name")
	}

	// Nothing destructive may have happened yet.
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); err != nil {
		t.Fatalf("the claim must still exist after capture: %v", err)
	}
	if !claim.DeletionTimestamp.IsZero() {
		t.Error("capture deleted the claim; capture is the pass that records state, not the pass that destroys it")
	}
}

// TestCaptureAppliesRetainWhenThePVStillSaysDelete closes the gap
// https://localvolume.k8s.maxf.dev/docs/runbooks/migration/ (Step 1)
// discloses: Tier 1 itself has no tooling that verifies the patch landed
// -- that verification belongs to the Tier 3 swap step.
func TestCaptureAppliesRetainWhenThePVStillSaysDelete(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)

	name := "capture-retain"
	className := "swap-retain-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	pv = mustCreatePV(t, pv)
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	mustCreateBoundClaim(t, ns, claimName, pv.Name, className, nil)

	r, _ := newTestReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("capture pass: %v", err)
	}

	var readPV corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &readPV); err != nil {
		t.Fatalf("reading the PV back: %v", err)
	}
	if readPV.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Fatalf("reclaim policy is %q after capture, want Retain — while it says Delete, "+
			"upstream's deleter rm -rf's the directory the moment the claim goes away, and "+
			"step 3a is about to delete that claim", readPV.Spec.PersistentVolumeReclaimPolicy)
	}
}

// policy.Evaluate's row-0 branch returns policy.StepCapture without ever examining claim, so a
// triggered legacy PV whose named claim does not exist reaches capture() with claim
// == nil, which must not be a bare error — no event, exponential backoff forever
// — where it must behave like every other row-0 refusal.
func TestCaptureRefusesOnThePVWhenTheClaimIsMissing(t *testing.T) {
	requireEnvtest(t)
	name := "capture-no-claim"
	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	// swaptest.AdoptedVolume's spec.claim names swaptest.TenantClaimName(name); it is never
	// created here.
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))

	r, rec := newCapturingReconciler()
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("capture pass returned an error instead of a refusal: %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Error("no RequeueAfter set; nothing watches the missing PersistentVolumeClaim, so " +
			"without a timer this refusal would never be revisited")
	}
	ev := rec.onKind("PersistentVolume", "SwapNoClaim")
	if ev == nil {
		t.Fatalf("no SwapNoClaim event recorded on the PersistentVolume; events recorded: %+v", rec.events)
	}
	if ev.targetName != pv.Name {
		t.Errorf("SwapNoClaim event recorded against PersistentVolume %q, want %q", ev.targetName, pv.Name)
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap != nil {
		t.Errorf("spec.swap was written despite there being no claim to capture: %+v", read.Spec.Swap)
	}

	// A leftover guard: nothing else binds classify's
	// (metrics.go) replicated claim == nil check to capture()'s own --
	// this is the cheap version of that guard, asserting against the
	// SAME live objects the reconciler pass above just acted on that the
	// gauge's label is the event reason the reconciler actually emitted,
	// not a hand-maintained expectation that could drift from it.
	families := gather(t, &Collector{Reader: envClient, APIReader: envClient})
	if seriesWithLabels(seriesFor(families, "localvolume_swap_pending"),
		map[string]string{"state": ev.reason}) == nil {
		t.Errorf("gauge has no localvolume_swap_pending series with state=%q, though the "+
			"reconciler just recorded that exact event reason on the PersistentVolume", ev.reason)
	}
}

// This package's canonical bound-claim fixture sets no StorageClassName, which was
// refused forever after the reconciler had already durably patched the tenant's PV
// to Retain. It must instead capture the PV's ORIGINAL reclaim policy, observed
// before that patch, since there is no StorageClass to point the replacement at.
func TestCaptureFallsBackToThePVsOriginalReclaimPolicyWhenTheClaimNamesNoClass(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "capture-no-class"

	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	pv = mustCreatePV(t, pv)
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)

	claim := swaptest.BoundClaim(ns, claimName, pv.Name) // StorageClassName left nil, deliberately
	if err := envClient.Create(envtestCtx, claim); err != nil {
		t.Fatalf("creating PersistentVolumeClaim %s/%s: %v", ns, claimName, err)
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := envClient.Status().Update(envtestCtx, claim); err != nil {
		t.Fatalf("writing status for PersistentVolumeClaim %s/%s: %v", ns, claimName, err)
	}

	r, _ := newTestReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("capture pass: %v", err)
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap == nil {
		t.Fatalf("capture did not write spec.swap")
	}
	if got, want := read.Spec.Swap.ReclaimPolicy, string(corev1.PersistentVolumeReclaimDelete); got != want {
		t.Errorf("spec.swap.reclaimPolicy = %q, want %q -- the PV's ORIGINAL policy, "+
			"captured before this pass patched it to Retain", got, want)
	}

	var readPV corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pv.Name}, &readPV); err != nil {
		t.Fatalf("reading the PV back: %v", err)
	}
	if readPV.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("PV reclaim policy is %q after capture, want Retain -- the patch applies "+
			"regardless of the ReclaimPolicy fallback", readPV.Spec.PersistentVolumeReclaimPolicy)
	}
}

// TestCaptureResolvesTheClassFromTheBetaAnnotation exercises the annotation through a
// real apiserver: a claim naming its class ONLY through the beta
// annotation, with that class carrying Retain, must record Retain in
// spec.swap.reclaimPolicy. A field-only resolution takes
// the no-class fallback -- the legacy PV's pre-patch policy, Delete here
// -- so Delete is what the wrong implementation writes.
func TestCaptureResolvesTheClassFromTheBetaAnnotation(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "capture-beta-annotation"
	const className = "beta-retain"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimRetain)

	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	pv = mustCreatePV(t, pv)
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)

	// StorageClassName left nil, deliberately: the class is named ONLY by
	// the deprecated annotation, the shape an old cluster's claims have.
	claim := swaptest.BoundClaim(ns, claimName, pv.Name)
	claim.Annotations = map[string]string{"volume.beta.kubernetes.io/storage-class": className}
	if err := envClient.Create(envtestCtx, claim); err != nil {
		t.Fatalf("creating PersistentVolumeClaim %s/%s: %v", ns, claimName, err)
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := envClient.Status().Update(envtestCtx, claim); err != nil {
		t.Fatalf("writing status for PersistentVolumeClaim %s/%s: %v", ns, claimName, err)
	}

	r, _ := newTestReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("capture pass: %v", err)
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap == nil {
		t.Fatalf("capture did not write spec.swap")
	}
	// The wrong implementation -- the field alone -- takes the no-class
	// fallback and records the PV's original policy, Delete. Retain here
	// can only have come from the class the annotation names.
	if got, want := read.Spec.Swap.ReclaimPolicy, string(corev1.PersistentVolumeReclaimRetain); got != want {
		t.Errorf("spec.swap.reclaimPolicy = %q, want %q -- the class named by "+
			"volume.beta.kubernetes.io/storage-class, not the no-class fallback", got, want)
	}
}

// A claim naming a nonexistent StorageClass gets a capture refusal on the PV,
// not the LocalVolume.
func TestCaptureRefusesOnThePVWhenTheNamedStorageClassDoesNotExist(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "capture-missing-class"

	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	mustCreateBoundClaim(t, ns, claimName, pv.Name, "swap-class-does-not-exist", nil)

	r, rec := newCapturingReconciler()
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("capture pass returned an error instead of a refusal: %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Error("no RequeueAfter set")
	}
	ev := rec.onKind("PersistentVolume", string(policy.RefusalNoStorageClass))
	if ev == nil {
		t.Fatalf("no %s event recorded on the PersistentVolume; events recorded: %+v", policy.RefusalNoStorageClass, rec.events)
	}
	if ev.targetName != pv.Name {
		t.Errorf("%s event recorded against PersistentVolume %q, want %q", policy.RefusalNoStorageClass, ev.targetName, pv.Name)
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap != nil {
		t.Errorf("spec.swap was written despite the named StorageClass not existing: %+v", read.Spec.Swap)
	}

	// A leftover guard -- see the same block in
	// TestCaptureRefusesOnThePVWhenTheClaimIsMissing for why this exists.
	families := gather(t, &Collector{Reader: envClient, APIReader: envClient})
	if seriesWithLabels(seriesFor(families, "localvolume_swap_pending"),
		map[string]string{"state": ev.reason}) == nil {
		t.Errorf("gauge has no localvolume_swap_pending series with state=%q, though the "+
			"reconciler just recorded that exact event reason on the PersistentVolume", ev.reason)
	}
}

// Untouched volumes do not need the uncached namespace-wide Pod list.
func TestReconcileDoesNotListPodsWhenNothingRequestsASwap(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "no-swap-no-pod-list"

	pv := mustCreatePV(t, swaptest.WithoutTrigger(swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)))
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	mustCreateBoundClaim(t, ns, claimName, pv.Name, "irrelevant-class-never-read", nil)

	watchClient, err := client.NewWithWatch(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		t.Fatalf("building a watch-capable client: %v", err)
	}
	var podListCalls int
	counting := interceptor.NewClient(watchClient, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				podListCalls++
			}
			return c.List(ctx, list, opts...)
		},
	})

	r := &Reconciler{Client: envClient, APIReader: counting, Recorder: record.NewFakeRecorder(4)}
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if result.RequeueAfter != 0 {
		t.Errorf("unexpected RequeueAfter %v for a volume nobody asked to swap (policy.StepIgnore)", result.RequeueAfter)
	}
	if podListCalls != 0 {
		t.Errorf("Reconcile listed Pods %d time(s) for a volume nobody asked to swap; "+
			"policy.Evaluate's row-1 pod gate is unreachable until a swap is requested", podListCalls)
	}
}

// Fails an injected error on the Retain Update and asserts spec.swap was NOT
// written. Against the correct code this passes trivially, because the patch and
// verify run before spec.swap is built — but if the two were reordered, spec.swap
// would already be durably written when the injected failure returns.
func TestCaptureOrderingIsPinnedByAFailedRetainPatch(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "capture-ordering-pin"
	className := "swap-ordering-pin-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	pv = mustCreatePV(t, pv)
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	mustCreateBoundClaim(t, ns, claimName, pv.Name, className, nil)

	watchClient, err := client.NewWithWatch(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		t.Fatalf("building a watch-capable client: %v", err)
	}
	failing := interceptor.NewClient(watchClient, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*corev1.PersistentVolume); ok {
				return fmt.Errorf("injected failure: the Retain patch is refused by this test")
			}
			return c.Update(ctx, obj, opts...)
		},
	})

	r := &Reconciler{Client: failing, APIReader: envClient, Recorder: record.NewFakeRecorder(4)}
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err == nil {
		t.Fatal("expected an error when the Retain patch fails, got nil")
	}

	read := mustGet(t, volume.Name)
	if read.Spec.Swap != nil {
		t.Errorf("spec.swap was written even though the Retain patch failed: %+v", read.Spec.Swap)
	}
}

// capture() writes spec.swap, which self-triggers the watch, and before the
// policy.StepDeleteClaim branch existed the very next pass fell into Reconcile's default
// case and errored. This reconciles twice against the SAME request — the second
// pass is what a real watch re-delivery would trigger.
func TestSwapDeletesTheClaimOnThePassAfterCapture(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "delete-claim-after-capture"
	className := "swap-delete-claim-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	claimName := swaptest.TenantClaimName(name)
	mustCreateBoundClaim(t, ns, claimName, pv.Name, className, nil)

	r, rec := newCapturingReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("capture pass: %v", err)
	}
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("deleting claim on the pass after capture: %v", err)
	}

	// The claim is Terminating, not gone: the apiserver stamps every PVC with
	// pvc-protection on create and envtest runs no controller that clears it, so a
	// deleted PVC still returns from Get with only a deletionTimestamp set.
	claimKey := client.ObjectKey{Namespace: ns, Name: claimName}
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, claimKey, &claim); err != nil {
		t.Fatalf("reading the claim back: %v", err)
	}
	if claim.DeletionTimestamp.IsZero() {
		t.Fatal("the claim was not deleted")
	}

	ev := rec.onKind("LocalVolume", "SwapClaimDeleted")
	if ev == nil {
		t.Fatalf("no SwapClaimDeleted event recorded on the LocalVolume; events: %+v", rec.events)
	}

	// SEAM: nothing above proves that what capture() WROTE into formerPVUID is what
	// deleteVolume's precondition ACCEPTS — the capture test only asserts the field
	// is non-empty, and the happy path overwrites it with a UID the test built. A
	// capture bug storing any non-empty wrong value (the claim's UID is the
	// realistic mistake) would pass every test and first fail as a permanent
	// Conflict, on a volume whose PVC is already gone.
	claim.Finalizers = nil
	if err := envClient.Update(envtestCtx, &claim); err != nil {
		t.Fatalf("stripping the claim's pvc-protection finalizer: %v", err)
	}
	if err := envClient.Get(envtestCtx, claimKey, &claim); !apierrors.IsNotFound(err) {
		t.Fatalf("the claim must be fully gone once its finalizer is stripped: err=%v", err)
	}

	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("delete-volume pass returned an error instead of deleting the PV: %v -- if "+
			"this is a Conflict, capture()'s formerPVUID and deleteVolume()'s precondition "+
			"have come apart", err)
	}

	var deletedPV corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pv.Name}, &deletedPV); err != nil {
		t.Fatalf("reading the PV back: %v", err)
	}
	if deletedPV.DeletionTimestamp.IsZero() {
		t.Fatal("the PV was not deleted on the pass after the claim was fully gone -- the UID " +
			"precondition rejected it, which means capture() did not write the UID this PV " +
			"actually carries")
	}
}

// policy.StepDeleteVolume's happy path, reached from an already-captured volume whose claim
// is already absent — the state 3a's delete leaves behind. FormerPVUID is
// overwritten with the REAL PV's UID, since the fixture's placeholder would fail
// the live precondition this step performs.
func TestSwapDeletesTheLegacyPVWhenTheClaimIsGone(t *testing.T) {
	requireEnvtest(t)
	name := "delete-volume-happy"
	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))

	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	volume.Spec.Swap.FormerPVUID = string(pv.UID)
	// spec.swap.Claim still names swaptest.TenantClaimName(name) in swaptest.ClaimNamespace
	// (swaptest.WithSwap's own snapshot), and that claim is never created here --
	// modelling exactly what 3a's delete leaves behind: a snapshot that
	// still NAMES the claim (completion does not clear it until
	// policy.StepComplete) but no live object for policy.ClaimName's Get to find.
	volume = mustCreateVolume(t, volume)

	r, rec := newCapturingReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var readPV corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: pv.Name}, &readPV); err != nil {
		t.Fatalf("reading the PV back: %v", err)
	}
	if readPV.DeletionTimestamp.IsZero() {
		t.Fatal("the PV was not deleted -- envtest carries kubernetes.io/pv-protection with " +
			"no controller to clear it, so a deleted PV still returns from Get with only a " +
			"deletionTimestamp set, not NotFound")
	}

	ev := rec.onKind("LocalVolume", "SwapVolumeDeleted")
	if ev == nil {
		t.Fatalf("no SwapVolumeDeleted event recorded on the LocalVolume; events: %+v", rec.events)
	}
}

// The scale-down gate: this says out loud that scaling the workload down is the
// operator's, rather than issuing a delete and hoping — a claim deleted while a pod
// holds it sits in Terminating behind pvc-protection, two objects away from the
// symptom.
func TestSwapRefusesWhileAPodStillHoldsTheClaim(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "pod-gate"
	className := "swap-pod-gate-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	claimName := swaptest.TenantClaimName(name)
	captured := mustCreateBoundClaim(t, ns, claimName, pv.Name, className, nil)

	volume := mustCreateVolume(t, swaptest.CapturedAs(swaptest.WithSwap(swaptest.AdoptedVolume(name)), captured))

	pod := swaptest.PodUsing(ns, "postgres-0", claimName)
	if err := envClient.Create(envtestCtx, pod); err != nil {
		t.Fatalf("creating Pod %s/%s: %v", ns, pod.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, pod) })

	r, rec := newCapturingReconciler()
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("reconciling: %v", err)
	}

	// THE REQUEUE, the assertion this case was missing until the live e2e went
	// looking. The remedy for this refusal is deleting the POD, and only LocalVolume
	// and PersistentVolume are watched — so without a timer the documented
	// scale-down produces no event this reconciler ever sees.
	if result.RequeueAfter <= 0 {
		t.Errorf("Reconcile returned RequeueAfter %v for a %s refusal, want a positive period. "+
			"Deleting the pod is the remedy and no watch covers it, so a zero here means the "+
			"operator scales the workload down and nothing ever happens",
			result.RequeueAfter, policy.RefusalClaimInUse)
	}

	var claim corev1.PersistentVolumeClaim
	claimKey := client.ObjectKey{Namespace: ns, Name: claimName}
	if err := envClient.Get(envtestCtx, claimKey, &claim); err != nil {
		t.Fatalf("the claim must survive: %v", err)
	}
	if !claim.DeletionTimestamp.IsZero() {
		t.Fatal("the claim was deleted while a pod still held it; that wedges it in " +
			"Terminating behind pvc-protection")
	}

	ev := rec.onKind("LocalVolume", string(policy.RefusalClaimInUse))
	if ev == nil {
		t.Fatalf("no %s event recorded on the LocalVolume; events: %+v", policy.RefusalClaimInUse, rec.events)
	}
	// The event must NAME the pod, not count them.
	if !strings.Contains(ev.message, "postgres-0") {
		t.Errorf("event message does not name the pod postgres-0: %q", ev.message)
	}
}

// Pins the precondition capture() writes to spec.swap.formerPVUID, and can only
// exist in envtest: controller-runtime's fake client honours
// Preconditions.ResourceVersion on Delete but SILENTLY IGNORES Preconditions.UID.
func TestDeleteVolumeRefusesAPVThatWasReplacedUnderTheSameName(t *testing.T) {
	requireEnvtest(t)
	name := "delete-volume-uid-mismatch"

	// The live PV under this name -- created AFTER the UID this volume's
	// spec.swap.formerPVUID names, modelling a concurrent writer that
	// recreated the name in between.
	livePV := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))

	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	volume.Spec.Swap.FormerPVUID = "00000000-0000-0000-0000-000000000000" // names no live object
	volume = mustCreateVolume(t, volume)

	r, _ := newCapturingReconciler()
	_, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err == nil {
		t.Fatal("reconcile succeeded; the UID precondition must fail as a Conflict rather " +
			"than deleting the PV that currently holds the name")
	}

	var pv corev1.PersistentVolume
	if getErr := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &pv); getErr != nil {
		t.Fatalf("the live PV must survive: %v", getErr)
	}
	if !pv.DeletionTimestamp.IsZero() {
		t.Fatal("the live PV was deleted despite the UID mismatch -- note envtest PVs carry " +
			"pv-protection with no controller to clear it, so a Get alone would not have " +
			"caught this")
	}
	if pv.UID != livePV.UID {
		t.Fatalf("the PV named %s changed UID entirely during this test, which would make "+
			"this assertion meaningless: got %s, want %s", volume.Name, pv.UID, livePV.UID)
	}
}

// claimSurvives fails unless the claim still exists, carries want's UID and is not
// being deleted. Get alone proves nothing: envtest PVCs keep pvc-protection.
func claimSurvives(t *testing.T, want *corev1.PersistentVolumeClaim) {
	t.Helper()
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, client.ObjectKeyFromObject(want), &claim); err != nil {
		t.Fatalf("the claim must survive: %v", err)
	}
	if claim.UID != want.UID {
		t.Fatalf("claim uid = %s, want %s", claim.UID, want.UID)
	}
	if !claim.DeletionTimestamp.IsZero() {
		t.Fatal("the swap deleted a claim it never captured")
	}
}

// requireForeignClaimRefusal checks everything that makes the refusal visible and
// self-clearing: the event on the object an operator is looking at, the timer, since
// deleting the claim reaches no watch, and the gauge.
func requireForeignClaimRefusal(t *testing.T, rec *capturingRecorder, result reconcile.Result, kind string) {
	t.Helper()
	ev := rec.onKind(kind, string(policy.RefusalForeignClaim))
	if ev == nil {
		t.Fatalf("no %s event on the %s; events: %+v", policy.RefusalForeignClaim, kind, rec.events)
	}
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want a positive period: the remedy is deleting a "+
			"PersistentVolumeClaim, which nothing watches", result.RequeueAfter)
	}
	families := gather(t, &Collector{Reader: envClient, APIReader: envClient})
	if seriesWithLabels(seriesFor(families, "localvolume_swap_pending"),
		map[string]string{"state": string(policy.RefusalForeignClaim)}) == nil {
		t.Errorf("no localvolume_swap_pending series with state=%q", policy.RefusalForeignClaim)
	}
}

// The sequence the refusal exists for: the tenant's claim is deleted and recreated
// mid-swap, and the new one binds a natively provisioned volume. Once the operator
// removes it the swap carries on from the snapshot.
func TestSwapLeavesARecreatedClaimAlone(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)

	for _, tc := range []struct {
		name, volumeName string
	}{
		{name: "recreated-bound-elsewhere", volumeName: "pvc-native-b"},
		{name: "recreated-unbound", volumeName: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			className := tc.name + "-class"
			mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)
			pv := mustCreatePV(t, swaptest.LegacyPV(tc.name, swaptest.TestPoolPath+"/"+tc.name))
			volume := mustCreateVolume(t, swaptest.AdoptedVolume(tc.name))
			claimName := swaptest.TenantClaimName(tc.name)
			mustCreateBoundClaim(t, ns, claimName, pv.Name, className, nil)

			r, rec := newCapturingReconciler()
			if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
				t.Fatalf("capture pass: %v", err)
			}

			var original corev1.PersistentVolumeClaim
			if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &original); err != nil {
				t.Fatal(err)
			}
			if err := envClient.Delete(envtestCtx, &original); err != nil {
				t.Fatal(err)
			}
			stripClaimFinalizer(t, ns, claimName)
			recreated := mustCreateBoundClaim(t, ns, claimName, tc.volumeName, className, nil)

			result, err := r.Reconcile(envtestCtx, requestFor(volume))
			if err != nil {
				t.Fatalf("pass after the claim was recreated: %v", err)
			}
			claimSurvives(t, recreated)
			requireForeignClaimRefusal(t, rec, result, "LocalVolume")
			if read := mustGet(t, volume.Name); read.Spec.Swap == nil || read.Spec.Swap.Claim == nil {
				t.Fatal("the snapshot was dropped; it is all that is left of the tenant's claim")
			}

			if err := envClient.Delete(envtestCtx, recreated); err != nil {
				t.Fatal(err)
			}
			stripClaimFinalizer(t, ns, claimName)
			if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
				t.Fatalf("pass after the foreign claim was removed: %v", err)
			}
			if rec.onKind("LocalVolume", "SwapVolumeDeleted") == nil {
				t.Errorf("the swap did not resume; events: %+v", rec.events)
			}
		})
	}
}

// Before capture there is nothing to abandon yet, so the refusal must leave no
// trace: no snapshot, and no Retain patched onto the legacy PV.
func TestCaptureRefusesAClaimBoundToAnotherVolume(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "capture-foreign"
	className := "capture-foreign-class"
	mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)

	legacy := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	legacy.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	mustCreatePV(t, legacy)
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	foreign := mustCreateBoundClaim(t, ns, swaptest.TenantClaimName(name), "pvc-native-c", className, nil)

	r, rec := newCapturingReconciler()
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	requireForeignClaimRefusal(t, rec, result, "PersistentVolume")
	claimSurvives(t, foreign)
	if read := mustGet(t, name); read.Spec.Swap != nil {
		t.Errorf("spec.swap was written from a claim belonging to another volume: %+v", read.Spec.Swap)
	}
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatal(err)
	}
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("reclaimPolicy = %s, want it untouched", pv.Spec.PersistentVolumeReclaimPolicy)
	}
}

// The delete is decided against a claim read moments earlier. These cases change the
// claim in between, which only the delete's own preconditions can catch, and only a
// real apiserver honours: the fake client ignores Preconditions.UID.
func TestDeleteClaimIsPreconditionedOnTheClaimItWasDecidedFor(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)

	for _, tc := range []struct {
		name string
		// between runs after the decision and returns the claim that must survive.
		between func(t *testing.T, claimName, className string) *corev1.PersistentVolumeClaim
	}{
		{
			name: "recreated-in-between",
			between: func(t *testing.T, claimName, className string) *corev1.PersistentVolumeClaim {
				var claim corev1.PersistentVolumeClaim
				if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); err != nil {
					t.Fatal(err)
				}
				if err := envClient.Delete(envtestCtx, &claim); err != nil {
					t.Fatal(err)
				}
				stripClaimFinalizer(t, ns, claimName)
				return mustCreateBoundClaim(t, ns, claimName, "pvc-native-d", className, nil)
			},
		},
		{
			name: "bound-elsewhere-in-between",
			between: func(t *testing.T, claimName, _ string) *corev1.PersistentVolumeClaim {
				var claim corev1.PersistentVolumeClaim
				if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); err != nil {
					t.Fatal(err)
				}
				claim.Spec.VolumeName = "pvc-native-e"
				if err := envClient.Update(envtestCtx, &claim); err != nil {
					t.Fatal(err)
				}
				return &claim
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			className := tc.name + "-class"
			mustCreateStorageClass(t, className, corev1.PersistentVolumeReclaimDelete)
			mustCreatePV(t, swaptest.LegacyPV(tc.name, swaptest.TestPoolPath+"/"+tc.name))
			claimName := swaptest.TenantClaimName(tc.name)
			captured := mustCreateBoundClaim(t, ns, claimName, "", className, nil)
			volume := mustCreateVolume(t, swaptest.CapturedAs(
				swaptest.WithSwap(swaptest.AdoptedVolume(tc.name)), captured))

			watchClient, err := client.NewWithWatch(envCfg, client.Options{Scheme: envScheme})
			if err != nil {
				t.Fatalf("building a watch-capable client: %v", err)
			}
			var survivor *corev1.PersistentVolumeClaim
			racing := interceptor.NewClient(watchClient, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						// The resourceVersion alone would catch both races, so only the request
						// itself shows that the captured UID is sent.
						var sent client.DeleteOptions
						sent.ApplyOptions(opts)
						if sent.Preconditions == nil || sent.Preconditions.UID == nil ||
							*sent.Preconditions.UID != captured.UID {
							t.Errorf("preconditions = %+v, want the captured uid %s", sent.Preconditions, captured.UID)
						}
						survivor = tc.between(t, claimName, className)
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			r := &Reconciler{Client: racing, APIReader: envClient, Recorder: record.NewFakeRecorder(8)}
			_, err = r.Reconcile(envtestCtx, requestFor(volume))
			if survivor == nil {
				t.Fatal("the pass never reached the claim delete, so the race was not exercised")
			}
			if !apierrors.IsConflict(err) {
				t.Errorf("err = %v, want a Conflict, which retries the decision", err)
			}
			claimSurvives(t, survivor)
		})
	}
}

// mustCreatePool creates the LocalVolumePool every volume fixture names, with
// identityKey as its nodeIdentityKey. createReplacement Gets it by that name, so
// every case reaching step 4 needs one.
func mustCreatePool(t *testing.T, identityKey string) *v1alpha1.LocalVolumePool {
	t.Helper()
	pool := swaptest.SwapPool(identityKey)
	if err := envClient.Create(envtestCtx, pool); err != nil {
		t.Fatalf("creating LocalVolumePool %s: %v", pool.Name, err)
	}
	t.Cleanup(func() { _ = envClient.Delete(envtestCtx, pool) })
	return pool
}

// Drives steps 4 and 5 as two consecutive real reconciles against the same request
// rather than asserting each from a hand-built fixture: those transitions are ones
// policy.Evaluate makes from OBSERVED state, so feeding each step its own starting fixture
// would prove the executors work and nothing about whether the sequence advances.
func TestSwapCreatesTheReplacementThenRecreatesTheClaim(t *testing.T) {
	requireEnvtest(t)
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	name := "replacement-then-claim"
	mustCreatePool(t, pools.DefaultNodeIdentityKey)

	volume := mustCreateVolume(t, swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume(name), "swap-replay-class"))

	r, rec := newCapturingReconciler()
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("create-replacement pass: %v", err)
	}

	// Reading it back rather than trusting policy.BuildReplacement's return
	// value is the point of doing this in envtest at all: a real
	// apiserver validates spec.nodeAffinity, spec.capacity and
	// spec.accessModes, and internal/policy/swap's table cannot.
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("the replacement PV must have been created: %v", err)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csi.DriverName {
		t.Fatalf("the created PV is not a CSI volume for this driver: %+v", pv.Spec)
	}
	if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != "" {
		t.Fatalf("the created PV's claimRef must be pre-bound with no UID, got %+v",
			pv.Spec.ClaimRef)
	}
	if ev := rec.onKind("LocalVolume", "SwapReplacementCreated"); ev == nil {
		t.Fatalf("no SwapReplacementCreated event on the LocalVolume; events: %+v", rec.events)
	}

	// Second pass: the PV now exists and is not legacy, and the claim is
	// still absent -- policy.Evaluate's row-4 return.
	if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
		t.Fatalf("recreate-claim pass: %v", err)
	}

	claimKey := client.ObjectKey{Namespace: ns, Name: swaptest.TenantClaimName(name)}
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, claimKey, &claim); err != nil {
		t.Fatalf("the claim must have been recreated: %v", err)
	}
	if claim.Spec.VolumeName != volume.Name {
		t.Errorf("recreated claim names volume %q, want %q", claim.Spec.VolumeName, volume.Name)
	}
	if got := claim.Labels["app"]; got != "postgres" {
		t.Errorf("recreated claim lost tenant label app=%q; the snapshot is typed precisely "+
			"so this is checkable", got)
	}
	for _, forbidden := range policy.BindingControlAnnotations() {
		if _, present := claim.Annotations[forbidden]; present {
			t.Errorf("recreated claim carries %q; see policy.BindingControlAnnotations "+
				"(internal/policy/swap/replacement.go) for what replaying it does to the binder", forbidden)
		}
	}
	if got := claim.Annotations["backup.example.com/schedule"]; got != "nightly" {
		t.Errorf("recreated claim lost the tenant's own annotation: got %q", got)
	}
	if ev := rec.onKind("LocalVolume", "SwapClaimRecreated"); ev == nil {
		t.Fatalf("no SwapClaimRecreated event on the LocalVolume; events: %+v", rec.events)
	}

	// Third pass. The claim exists and names the replacement PV, but its phase is
	// Pending: the apiserver supplies that on decode and envtest runs no binder to
	// move it on. policy.StepComplete requires Bound, so this must be policy.StepWait — the ceiling
	// of what an apiserver alone can show.
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("post-recreate pass: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Errorf("the pass after step 5 returned %+v, want a RequeueAfter: with no binder in "+
			"envtest the claim never reaches Bound, so policy.Evaluate must return policy.StepWait", result)
	}
	if ev := rec.onKind("LocalVolume", "SwapWaiting"); ev == nil {
		t.Fatalf("no SwapWaiting event after step 5; events: %+v", rec.events)
	}

	// And nothing completed the swap: completion clears the snapshot at
	// policy.StepComplete, so a snapshot still present is the check that the
	// gate held.
	after := mustGet(t, volume.Name)
	if after.Spec.Swap == nil || after.Spec.Swap.CompletedAt != nil || after.Spec.Swap.Claim == nil {
		t.Fatalf("the swap was marked complete without the claim ever binding: %+v",
			after.Spec.Swap)
	}
}

// The pool is where the node identity key comes from, and policy.RefusalPoolMissing's own
// doc sets out what falling back to the default key would cost — so a missing pool
// must stop step 4 rather than guess.
func TestReplacementIsRefusedWhenThePoolIsGone(t *testing.T) {
	requireEnvtest(t)
	name := "replacement-no-pool"

	volume := mustCreateVolume(t, swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume(name), "swap-replay-class"))

	r, rec := newCapturingReconciler()
	result, err := r.Reconcile(envtestCtx, requestFor(volume))
	if err != nil {
		t.Fatalf("a missing pool must be a refusal an operator can see, not an error on "+
			"controller-runtime's backoff: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Errorf("result = %+v, want a RequeueAfter: nothing watches LocalVolumePool, so "+
			"without a timer a pool created later would never be noticed", result)
	}

	ev := rec.onKind("LocalVolume", string(policy.RefusalPoolMissing))
	if ev == nil {
		t.Fatalf("no %s event on the LocalVolume; events: %+v", policy.RefusalPoolMissing, rec.events)
	}
	if !strings.Contains(ev.message, swaptest.TestPoolName) {
		t.Errorf("the refusal must NAME the pool an operator has to create; message was %q",
			ev.message)
	}

	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); !apierrors.IsNotFound(err) {
		t.Fatalf("a replacement PV was created despite the missing pool (err=%v, pv=%+v); it "+
			"would carry no resolvable node affinity", err, pv.Spec.NodeAffinity)
	}

	// A leftover guard -- see the same block in
	// TestCaptureRefusesOnThePVWhenTheClaimIsMissing for why this exists.
	// This is the worst-probed case: both the tenant's PV and PVC are
	// already gone here (policy.Evaluate's pv == nil, claim == nil fallthrough),
	// so this gauge is the only durable record of the wedge at all.
	families := gather(t, &Collector{Reader: envClient, APIReader: envClient})
	if seriesWithLabels(seriesFor(families, "localvolume_swap_pending"),
		map[string]string{"state": ev.reason}) == nil {
		t.Errorf("gauge has no localvolume_swap_pending series with state=%q, though the "+
			"reconciler just recorded that exact event reason on the LocalVolume", ev.reason)
	}
}

// swapClassReclaimPolicy is the reclaim policy every StorageClass
// setupSwapCandidate below builds carries. A shared constant rather than
// a value each caller repeats, so the completion tests below can assert
// spec.swap.ReclaimPolicy and the replacement PV's own reclaim policy
// against ONE value that is provably the same across every test case,
// rather than trusting two call sites not to drift apart.
const swapClassReclaimPolicy = corev1.PersistentVolumeReclaimDelete

// setupSwapCandidate creates everything one full run of the sequence needs: the
// namespace, a StorageClass, the pool createReplacement resolves by name, the
// triggered legacy PV, the Adopted LocalVolume, and the tenant's claim bound to the
// legacy PV. Every other object is looked up by name as the sequence advances,
// exactly as the reconciler itself does.
func setupSwapCandidate(t *testing.T, name string) *v1alpha1.LocalVolume {
	t.Helper()
	ns := swaptest.ClaimNamespace
	ensureNamespace(t, ns)
	mustCreateStorageClass(t, name+"-class", swapClassReclaimPolicy)
	mustCreatePool(t, pools.DefaultNodeIdentityKey)

	pv := mustCreatePV(t, swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	volume := mustCreateVolume(t, swaptest.AdoptedVolume(name))
	mustCreateBoundClaim(t, ns, swaptest.TenantClaimName(name), pv.Name, name+"-class", map[string]string{"app": "postgres"})
	return volume
}

// stripClaimFinalizer removes pvc-protection from the terminating claim, which
// envtest runs no controller to clear. Without it the claim stays Terminating
// forever and policy.Evaluate keeps returning policy.StepWait rather than reaching claim == nil.
func stripClaimFinalizer(t *testing.T, ns, name string) {
	t.Helper()
	key := client.ObjectKey{Namespace: ns, Name: name}
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, key, &claim); err != nil {
		t.Fatalf("reading PersistentVolumeClaim %s/%s to strip its finalizer: %v", ns, name, err)
	}
	claim.Finalizers = nil
	if err := envClient.Update(envtestCtx, &claim); err != nil {
		t.Fatalf("stripping PersistentVolumeClaim %s/%s's pvc-protection finalizer: %v", ns, name, err)
	}
	if err := envClient.Get(envtestCtx, key, &claim); !apierrors.IsNotFound(err) {
		t.Fatalf("PersistentVolumeClaim %s/%s must be fully gone once its finalizer is "+
			"stripped: err=%v", ns, name, err)
	}
}

// stripPVFinalizer is stripClaimFinalizer's PV-side twin:
// kubernetes.io/pv-protection, the finalizer
// TestSwapDeletesTheLegacyPVWhenTheClaimIsGone's own comment above
// measured the identical fact for PVs.
func stripPVFinalizer(t *testing.T, name string) {
	t.Helper()
	key := client.ObjectKey{Name: name}
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, key, &pv); err != nil {
		t.Fatalf("reading PersistentVolume %s to strip its finalizer: %v", name, err)
	}
	pv.Finalizers = nil
	if err := envClient.Update(envtestCtx, &pv); err != nil {
		t.Fatalf("stripping PersistentVolume %s's pv-protection finalizer: %v", name, err)
	}
	if err := envClient.Get(envtestCtx, key, &pv); !apierrors.IsNotFound(err) {
		t.Fatalf("PersistentVolume %s must be fully gone once its finalizer is stripped: err=%v",
			name, err)
	}
}

// bindClaim supplies the one write envtest's missing PV binder still owes a claim
// whose Spec.VolumeName policy.StepRecreateClaim already set: the binder's own separate
// status update moving Phase to Bound. It touches Status and nothing else rather
// than modelling a full binder.
func bindClaim(t *testing.T, ns, name string) {
	t.Helper()
	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: name}, &claim); err != nil {
		t.Fatalf("reading PersistentVolumeClaim %s/%s to bind it: %v", ns, name, err)
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := envClient.Status().Update(envtestCtx, &claim); err != nil {
		t.Fatalf("writing Bound status for PersistentVolumeClaim %s/%s: %v", ns, name, err)
	}
}

// driveToCompletion reconciles the named LocalVolume pass by pass until a pass has
// evaluated and executed policy.StepComplete. When the Step a pass is about to perform
// equals crashAfter, the Reconciler that just performed it is discarded and rebuilt.
func driveToCompletion(t *testing.T, name string, crashAfter policy.Step) {
	t.Helper()
	r, _ := newTestReconciler()
	hitCrashAfter := crashAfter == ""
	for {
		volume := mustGet(t, name)

		var pvPtr *corev1.PersistentVolume
		var pv corev1.PersistentVolume
		switch err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); {
		case apierrors.IsNotFound(err):
			pvPtr = nil
		case err != nil:
			t.Fatalf("reading PersistentVolume %s: %v", name, err)
		default:
			pvPtr = &pv
		}

		ns, claimName, ok := policy.ClaimName(volume)
		var claimPtr *corev1.PersistentVolumeClaim
		var claim corev1.PersistentVolumeClaim
		if ok {
			switch err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); {
			case apierrors.IsNotFound(err):
				claimPtr = nil
			case err != nil:
				t.Fatalf("reading PersistentVolumeClaim %s/%s: %v", ns, claimName, err)
			default:
				claimPtr = &claim
			}
		}

		var pods corev1.PodList
		if claimPtr != nil {
			if err := envClient.List(envtestCtx, &pods, client.InNamespace(ns)); err != nil {
				t.Fatalf("listing Pods in %s: %v", ns, err)
			}
		}

		verdict := policy.Evaluate(volume, pvPtr, claimPtr, pods.Items)
		if verdict.Step == policy.StepIgnore || verdict.Step == policy.StepRefuse || verdict.Step == policy.StepWait {
			t.Fatalf("driveToCompletion stalled on an unexpected verdict %+v for LocalVolume %s",
				verdict, name)
		}

		if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
			t.Fatalf("reconciling %s at step %s: %v", name, verdict.Step, err)
		}

		if verdict.Step == crashAfter {
			// Discard and rebuild -- see this function's own doc for why
			// this is measured to change nothing behaviourally, and kept
			// anyway.
			r, _ = newTestReconciler()
			hitCrashAfter = true
		}

		switch verdict.Step {
		case policy.StepDeleteClaim:
			stripClaimFinalizer(t, ns, claimName)
		case policy.StepDeleteVolume:
			stripPVFinalizer(t, name)
		case policy.StepRecreateClaim:
			bindClaim(t, ns, claimName)
		case policy.StepComplete:
			if !hitCrashAfter {
				t.Fatalf("driveToCompletion reached policy.StepComplete for %s without ever observing "+
					"verdict.Step == %q; a step was skipped and this drive silently degraded to "+
					"a happy path", name, crashAfter)
			}
			return
		}
	}
}

// TestCompletionClearsTheSnapshotButKeepsTheRecord pins the clear-on-completion rule.
// LocalVolume is cluster-scoped and the snapshot holds a tenant's PVC
// labels and annotations, so it is bounded to the migration window --
// the same argument status.stampCursor already makes for a tenant
// filename.
func TestCompletionClearsTheSnapshotButKeepsTheRecord(t *testing.T) {
	requireEnvtest(t)
	name := "completion-clears-snapshot"
	setupSwapCandidate(t, name)

	driveToCompletion(t, name, "")

	read := mustGet(t, name)
	if read.Spec.Swap == nil {
		t.Fatal("the completion record was removed entirely; completedAt is what makes the " +
			"record inert and what releases the delete guard")
	}
	if read.Spec.Swap.CompletedAt == nil {
		t.Error("completedAt is unset after completion")
	}
	if read.Spec.Swap.Claim != nil {
		t.Error("the claim snapshot survived completion; it holds tenant labels and " +
			"annotations in a cluster-scoped object")
	}
	if read.Spec.Claim == nil || read.Spec.Claim.UID == "" {
		t.Error("spec.claim's UID was not refreshed; the recreated PVC that now lives at " +
			"this namespace/name is a different apiserver object from the one capture() " +
			"snapshotted, with a UID the apiserver assigned fresh at create time")
	}

	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("reading the replacement PV back: %v", err)
	}
	if _, present := pv.Annotations[policy.AnnotationSwappedAt]; !present {
		t.Errorf("replacement PV carries no %s annotation after completion", policy.AnnotationSwappedAt)
	}
}

// A completed swap must be inert: the PV is now a CSI PV with no trigger, and
// completedAt is set, and either alone should be enough.
func TestACompletedSwapIsInert(t *testing.T) {
	requireEnvtest(t)
	name := "completed-swap-inert"
	setupSwapCandidate(t, name)
	driveToCompletion(t, name, "")

	assertInert(t, name)
}

// assertInert reconciles the LocalVolume named name twice more, with a
// fresh *Reconciler each time, and requires that the LocalVolume, the
// replacement PersistentVolume and the tenant's PersistentVolumeClaim all
// keep the SAME resourceVersion throughout -- nothing wrote to any of the
// three objects a completed swap still touches.
func assertInert(t *testing.T, name string) {
	t.Helper()
	ns := swaptest.ClaimNamespace
	claimName := swaptest.TenantClaimName(name)

	resourceVersions := func() (volume, pv, claim string) {
		v := mustGet(t, name)
		var p corev1.PersistentVolume
		if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &p); err != nil {
			t.Fatalf("%s: reading the replacement PV: %v", name, err)
		}
		var c corev1.PersistentVolumeClaim
		if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &c); err != nil {
			t.Fatalf("%s: reading the claim: %v", name, err)
		}
		return v.ResourceVersion, p.ResourceVersion, c.ResourceVersion
	}

	beforeVolume, beforePV, beforeClaim := resourceVersions()
	for i := 0; i < 2; i++ {
		r, _ := newTestReconciler()
		if _, err := r.Reconcile(envtestCtx, requestFor(mustGet(t, name))); err != nil {
			t.Fatalf("%s: reconciling a completed swap (pass %d): %v", name, i+1, err)
		}
	}
	afterVolume, afterPV, afterClaim := resourceVersions()

	if beforeVolume != afterVolume {
		t.Errorf("%s: reconciling a completed swap wrote to the LocalVolume (rv %s -> %s); "+
			"it must be a no-op", name, beforeVolume, afterVolume)
	}
	if beforePV != afterPV {
		t.Errorf("%s: reconciling a completed swap wrote to the replacement PV (rv %s -> %s)",
			name, beforePV, afterPV)
	}
	if beforeClaim != afterClaim {
		t.Errorf("%s: reconciling a completed swap wrote to the claim (rv %s -> %s)",
			name, beforeClaim, afterClaim)
	}
}

// assertSwapConverged is the SAME set of checks called after every interruption
// point below. "The final state is identical every time" is what running identical
// checks regardless of where the crash landed measures — a deep-equal between two
// LocalVolumes whose names and UIDs differ by construction could never work.
func assertSwapConverged(t *testing.T, name string) {
	t.Helper()
	ns := swaptest.ClaimNamespace
	claimName := swaptest.TenantClaimName(name)

	volume := mustGet(t, name)
	if volume.Spec.Swap == nil || volume.Spec.Swap.CompletedAt == nil {
		t.Fatalf("swap did not complete for %s: %+v", name, volume.Spec.Swap)
	}
	if volume.Spec.Swap.Claim != nil {
		t.Errorf("%s: claim snapshot survived completion: %+v", name, volume.Spec.Swap.Claim)
	}
	if got, want := volume.Spec.Swap.ReclaimPolicy, string(swapClassReclaimPolicy); got != want {
		t.Errorf("%s: spec.swap.reclaimPolicy = %q, want %q", name, got, want)
	}
	if volume.Spec.Claim == nil || volume.Spec.Claim.UID == "" {
		t.Fatalf("%s: spec.claim's UID was not refreshed after completion", name)
	}

	var claim corev1.PersistentVolumeClaim
	if err := envClient.Get(envtestCtx, client.ObjectKey{Namespace: ns, Name: claimName}, &claim); err != nil {
		t.Fatalf("%s: reading the final PersistentVolumeClaim: %v", name, err)
	}
	if claim.Status.Phase != corev1.ClaimBound {
		t.Errorf("%s: final claim phase = %q, want Bound", name, claim.Status.Phase)
	}
	if claim.Spec.VolumeName != name {
		t.Errorf("%s: final claim names volume %q, want %q", name, claim.Spec.VolumeName, name)
	}
	if volume.Spec.Claim.UID != string(claim.UID) {
		t.Errorf("%s: spec.claim.UID = %q, want the live claim's actual UID %q -- a value "+
			"copied from anywhere else (the deleted original claim, or the CR's own UID) "+
			"would coincidentally match in a fixture but not here, where the claim really "+
			"was deleted and recreated as a new object", name, volume.Spec.Claim.UID, claim.UID)
	}

	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("%s: reading the final replacement PV: %v", name, err)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csi.DriverName {
		t.Fatalf("%s: final PV is not a CSI volume for this driver: %+v", name, pv.Spec)
	}
	if _, present := pv.Annotations[policy.AnnotationSwappedAt]; !present {
		t.Errorf("%s: final PV carries no %s annotation", name, policy.AnnotationSwappedAt)
	}
	if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.Namespace != ns || pv.Spec.ClaimRef.Name != claimName {
		t.Errorf("%s: final PV claimRef = %+v, want %s/%s", name, pv.Spec.ClaimRef, ns, claimName)
	}
	if got, want := pv.Spec.PersistentVolumeReclaimPolicy, swapClassReclaimPolicy; got != want {
		t.Errorf("%s: final PV reclaimPolicy = %q, want %q", name, got, want)
	}

	// Convergence also means inert: assertInert's own check (shared with
	// TestACompletedSwapIsInert) run here too, so every drive in this
	// test proves the SAME terminal property against all three objects.
	assertInert(t, name)
}

// Measures the sequence's central claim as far as a stateless reconciler and a real
// apiserver can: every one of the five mid-sequence steps genuinely occurs, nothing
// is seeded, and the volume reaches the identical terminal state no matter which
// step this run singled out.
func TestSwapConvergesAtEveryStep(t *testing.T) {
	requireEnvtest(t)
	for _, stopAfter := range []policy.Step{
		policy.StepCapture, policy.StepDeleteClaim, policy.StepDeleteVolume,
		policy.StepCreateReplacement, policy.StepRecreateClaim,
	} {
		t.Run(string(stopAfter), func(t *testing.T) {
			name := "crash-" + strings.ToLower(string(stopAfter))
			setupSwapCandidate(t, name)
			driveToCompletion(t, name, stopAfter)
			assertSwapConverged(t, name)
		})
	}
}

// driveToRecreateClaim runs the sequence up to and including policy.StepRecreateClaim,
// leaving the recreated claim Bound and ready for policy.StepComplete, so the test below
// can drive that final step with its own injected failure. Unlike driveToCompletion
// it hard-codes the row order: its job is to reach a known fixture state, not to
// prove the sequence.
func driveToRecreateClaim(t *testing.T, name string) {
	t.Helper()
	r, _ := newTestReconciler()
	ns := swaptest.ClaimNamespace
	claimName := swaptest.TenantClaimName(name)
	for _, step := range []policy.Step{
		policy.StepCapture, policy.StepDeleteClaim, policy.StepDeleteVolume, policy.StepCreateReplacement, policy.StepRecreateClaim,
	} {
		volume := mustGet(t, name)
		if _, err := r.Reconcile(envtestCtx, requestFor(volume)); err != nil {
			t.Fatalf("reconciling %s at step %s: %v", name, step, err)
		}
		switch step {
		case policy.StepDeleteClaim:
			stripClaimFinalizer(t, ns, claimName)
		case policy.StepDeleteVolume:
			stripPVFinalizer(t, name)
		case policy.StepRecreateClaim:
			bindClaim(t, ns, claimName)
		}
	}
}

// Pins complete()'s ordering argument: the PV annotation write must land BEFORE the
// LocalVolume Update that sets completedAt, because completedAt is what stops this
// reconciler ever revisiting the volume.
func TestCompletionOrderingRecoversFromAFailedRecordUpdate(t *testing.T) {
	requireEnvtest(t)
	name := "completion-ordering-pin"
	setupSwapCandidate(t, name)
	driveToRecreateClaim(t, name)

	watchClient, err := client.NewWithWatch(envCfg, client.Options{Scheme: envScheme})
	if err != nil {
		t.Fatalf("building a watch-capable client: %v", err)
	}
	failing := interceptor.NewClient(watchClient, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1alpha1.LocalVolume); ok {
				return fmt.Errorf("injected failure: the completion record Update is refused by this test")
			}
			return c.Update(ctx, obj, opts...)
		},
	})

	r := &Reconciler{Client: failing, APIReader: envClient, Recorder: record.NewFakeRecorder(4)}
	if _, err := r.Reconcile(envtestCtx, requestFor(mustGet(t, name))); err == nil {
		t.Fatal("expected an error when the completion record Update fails, got nil")
	}

	// The PV write must have landed despite the injected failure on the
	// SECOND write -- if this is absent, the ordering this test exists
	// to pin has already broken.
	var pv corev1.PersistentVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &pv); err != nil {
		t.Fatalf("reading the replacement PV: %v", err)
	}
	if _, present := pv.Annotations[policy.AnnotationSwappedAt]; !present {
		t.Fatal("the PV annotation did not land even though only the LocalVolume Update was " +
			"failed; complete() must write the PV before the LocalVolume")
	}
	stuck := mustGet(t, name)
	if stuck.Spec.Swap == nil || stuck.Spec.Swap.CompletedAt != nil {
		t.Fatalf("completedAt was set despite the injected LocalVolume Update failure: %+v",
			stuck.Spec.Swap)
	}

	// Recover: a normal reconciler, no injected failure. completedAt is
	// still nil, so policy.Evaluate still returns policy.StepComplete rather than
	// policy.StepIgnore, and the retry can finish the job.
	r2, _ := newTestReconciler()
	if _, err := r2.Reconcile(envtestCtx, requestFor(stuck)); err != nil {
		t.Fatalf("recovering after the injected failure: %v", err)
	}
	assertSwapConverged(t, name)
}
