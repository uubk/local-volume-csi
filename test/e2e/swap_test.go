//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const (
	// Spelled out as LITERALS: they are what an operator types into `kubectl annotate`
	// and what the migration runbook prints, so they are API. Importing the constants
	// would let a rename sail through this suite green while every runbook broke.
	annotationSwap      = "localvolume.k8s.maxf.dev/swap"
	annotationSwappedAt = "localvolume.k8s.maxf.dev/swapped-at"

	// refusalClaimInUse is the event Reason internal/policy/swap's pod gate
	// carries (RefusalClaimInUse), and a literal for the
	// same reason: the migration runbook tells an operator to
	// look for exactly this string in `kubectl describe localvolume`.
	refusalClaimInUse = "ClaimInUse"

	// reasonLegacyCollecting is the Normal event
	// internal/controller/legacygc/reconciler.go emits when it begins collecting a
	// legacy PersistentVolume, and refusalGCAdopted is the Warning its
	// interlock emits instead (internal/policy/legacygc/evaluate.go's
	// RefusalAdopted). Step 10 below asserts on the absence of both.
	reasonLegacyCollecting = "LegacyCollecting"
	refusalGCAdopted       = "Adopted"

	// annotationProvisionedBy and provisionerLocalPath are the pair
	// legacygc.Ours (internal/policy/legacygc/evaluate.go) tests first. Step 10
	// asserts the legacy PV really carries them, so the composition
	// assertion is about a volume GC would otherwise act on rather than
	// one it was never going to look at.
	annotationProvisionedBy = "pv.kubernetes.io/provisioned-by"
	provisionerLocalPath    = "rancher.io/local-path"
)

// TestSwapMovesAVolumeToCSIWithoutMovingData is the migration e2e's second half:
// perform the Tier 3 swap, then verify the data again.
func TestSwapMovesAVolumeToCSIWithoutMovingData(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-swapped"
	const workloadName = "legacy-swap-writer"

	// --- 0. The pool collects, so only one thing saves this volume. --
	//
	// Legacy GC is opt-in and off by default, and leaving it off would make step 10's
	// composition assertion vacuous: GC would have declined on the policy gate whatever
	// else was true.
	patchPoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCDelete)
	t.Cleanup(func() { restorePoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCRetain) })

	// --- 1. A legacy volume under a real Deployment. -----------------
	//
	// A Deployment rather than a bare Pod, because the documented procedure is "scale
	// the workload down" and "scale up" and the reconciler enforces that those are the
	// operator's. Everything else is adoption_test.go's harness unchanged.
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, legacyClaim(namespace, claimName, legacyStorageClass), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy PVC: %v", err)
	}
	// Registered before the Deployment exists, so a failure anywhere
	// below still runs it, and registered AFTER newNamespace's cleanup so
	// it runs BEFORE it -- t.Cleanup is LIFO, and releaseSwappedVolume's
	// doc explains why that ordering is load-bearing.
	t.Cleanup(func() { releaseSwappedVolume(t, namespace, workloadName, claimName) })

	if _, err := clientset.AppsV1().Deployments(namespace).
		Create(ctx, swapWorkload(namespace, workloadName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the workload Deployment: %v", err)
	}
	legacyPod := waitForWorkloadPod(t, namespace, workloadName)
	writeLegacyTree(t, namespace, legacyPod)

	// --- 2. The checksum, taken from inside the pod. -----------------
	checksumBefore := treeChecksum(t, namespace, legacyPod)
	// The mount's ROOT as the container sees it, for the "without moving data" half of
	// this test's name. Taken here through the legacy mount and again through the CSI
	// mount in step 9, so the comparison is self-calibrating.
	mountRootBefore := mountRootOf(t, namespace, legacyPod, "/data")
	t.Logf("before the swap: tree checksum %s, /data mount root %q", checksumBefore, mountRootBefore)

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the bound legacy PVC: %v", err)
	}
	pvName := pvc.Spec.VolumeName
	if pvName == "" {
		t.Fatalf("the legacy PVC is not bound; upstream provisioned nothing")
	}
	claimUIDBefore := pvc.UID

	legacyPV, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the legacy PV: %v", err)
	}
	if legacyPV.Spec.HostPath == nil {
		t.Fatalf("PV %s carries no spec.hostPath (spec.local = %v); adoption_test.go measured "+
			"upstream v0.0.31 as emitting one, and the path assertions below read it",
			pvName, legacyPV.Spec.Local)
	}
	legacyPath := legacyPV.Spec.HostPath.Path
	legacyPVUID := legacyPV.UID

	// The two facts legacygc.Ours (internal/policy/legacygc/evaluate.go) tests
	// before anything else, asserted HERE rather than assumed, so step
	// 10's "GC never collected it" is a statement about a volume GC would
	// genuinely have acted on. Without both, that step would be measuring
	// a PV legacy GC was never going to look at in the first place.
	if got := legacyPV.Annotations[annotationProvisionedBy]; got != provisionerLocalPath {
		t.Fatalf("the legacy PV's %s is %q, want %q; without it legacygc.Ours returns false on "+
			"its FIRST conjunct and step 10 below asserts nothing at all",
			annotationProvisionedBy, got, provisionerLocalPath)
	}
	if got := legacyPV.Spec.PersistentVolumeReclaimPolicy; got != corev1.PersistentVolumeReclaimDelete {
		t.Fatalf("the legacy PV's reclaimPolicy is %q, want %q before the swap; step 1's "+
			"whole point is that the reconciler patches Retain onto a Delete PV, and step 10 "+
			"below rests on that patch being a real change of state", got,
			corev1.PersistentVolumeReclaimDelete)
	}

	// --- 3. Adopt it, per adoption_test.go. --------------------------
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, annotationAdopt)
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("annotating PV %s for adoption: %v", pvName, err)
	}

	var volume v1alpha1.LocalVolume
	eventually(t, 3*time.Minute, fmt.Sprintf("LocalVolume/%s to be Ready after adoption", pvName),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if volume.Status.Phase == v1alpha1.VolumePhaseReady {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s stampCursor=%q usedBytes=%d",
				volume.Status.Phase, volume.Status.StampCursor, volume.Status.UsedBytes), nil
		})
	// Both are row-0 preconditions in internal/policy/swap/evaluate.go's
	// PreconditionFailure, and a swap requested without them refuses as
	// NotAdopted or StampIncomplete rather than reaching the pod gate
	// step 5 exists to test.
	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Fatalf("spec.provenance = %q, want %q; swap's PreconditionFailure refuses anything "+
			"else as NotAdopted", volume.Spec.Provenance, v1alpha1.ProvenanceAdopted)
	}
	if volume.Status.StampCompletedAt == nil {
		t.Fatalf("status.stampCompletedAt is nil after Ready; swap's PreconditionFailure " +
			"refuses that as StampIncomplete")
	}

	// --- 4. The StorageClass, once, before any swap. ----------
	//
	// The runbook is explicit that this is cluster-wide and happens before the FIRST
	// swap is requested: capture() resolves the replacement PV's reclaim policy from the
	// StorageClass the captured claim names, and refuses if it is absent.
	recreateStorageClassUnderCSI(t, legacyStorageClass)

	// --- 5. Ask for the swap, and meet the pod gate. -----------------
	swapPatch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, annotationSwap)
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, []byte(swapPatch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("annotating PV %s for the swap: %v", pvName, err)
	}

	// The capture must land FIRST, and asserting it separately is what makes the refusal
	// below a test of the pod gate rather than of anything that refuses earlier.
	eventually(t, 3*time.Minute, fmt.Sprintf("LocalVolume/%s to capture the swap", pvName),
		func(ctx context.Context) (bool, string, error) {
			var observed v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &observed); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if observed.Spec.Swap != nil {
				volume = observed
				return true, "", nil
			}
			return false, "spec.swap is still nil; " + recentEventsFor(ctx, pvName), nil
		})
	if volume.Spec.Swap.CompletedAt != nil {
		t.Fatalf("spec.swap.completedAt is already set while %s/%s is still running; the swap "+
			"ran to completion past a pod holding the claim, which is exactly the wedge "+
			"a terminal pod creates", namespace, legacyPod)
	}
	// And step 10 below depends on it: capture() patches Retain
	// onto the legacy PV and re-reads to verify, strictly before it
	// writes spec.swap.
	retained, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the legacy PV after capture: %v", err)
	}
	if got := retained.Spec.PersistentVolumeReclaimPolicy; got != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("the legacy PV's reclaimPolicy is %q after capture, want %q (step 1's patch). "+
			"Under Delete, upstream's own deleter rm -rf's the directory the moment "+
			"step 3a deletes the claim", got, corev1.PersistentVolumeReclaimRetain)
	}
	// Resolved from the class step 4 recreated rather than
	// from the Retain the line above just verified. capture() reads the
	// class the captured claim names; the runbook warns operators
	// about exactly this, so it is worth pinning.
	if got := volume.Spec.Swap.ReclaimPolicy; got != string(corev1.PersistentVolumeReclaimDelete) {
		t.Errorf("spec.swap.reclaimPolicy = %q, want %q -- the policy carried by StorageClass "+
			"%s as step 4 recreated it, not the Retain that step 1 patched onto the PV",
			got, corev1.PersistentVolumeReclaimDelete, legacyStorageClass)
	}

	// THE POD GATE. This is the assertion that could not be made one
	// layer down, and it is made in two halves because either alone
	// passes against a broken gate: an event that fires while the delete
	// goes ahead anyway, or a delete that is withheld for some reason
	// nobody can see.
	refusal := waitForWarningEvent(t, pvName, refusalClaimInUse, 3*time.Minute)
	if !strings.Contains(refusal.Message, legacyPod) {
		t.Errorf("the %s refusal does not NAME the pod holding the claim (%s): %q. Verdict.Pods "+
			"(internal/policy/swap/evaluate.go) exists so an operator is told what to scale down; a "+
			"count alone sends them looking", refusalClaimInUse, legacyPod, refusal.Message)
	}
	// The other half: nothing was deleted. A window rather than a point,
	// for the reason consistently() (framework_test.go) was added --
	// a single Get here passes against an implementation that issues the
	// delete a moment later.
	consistently(t, 30*time.Second, "the tenant's claim to survive the refusal",
		func(ctx context.Context) (bool, string, error) {
			observed, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
				Get(ctx, claimName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, fmt.Sprintf("PersistentVolumeClaim %s/%s was DELETED while pod %s "+
					"still referenced it; that is the wedge the gate exists to prevent "+
					"", namespace, claimName, legacyPod), nil
			}
			if err != nil {
				return false, "", err
			}
			if !observed.DeletionTimestamp.IsZero() {
				return false, fmt.Sprintf("the claim carries deletionTimestamp %v while pod %s "+
					"still references it", observed.DeletionTimestamp, legacyPod), nil
			}
			return true, "", nil
		})

	// --- 6. Scale the workload down, the operator's. -
	scaleWorkload(t, namespace, workloadName, 0)
	waitForNoWorkloadPods(t, namespace, workloadName)

	// --- 7. Wait for the swap to complete. ---------------------------
	//
	// "Complete" is four things together, not one. All four are asserted because
	// completedAt alone is set in the same Update that clears the snapshot — so a
	// completedAt beside a stale snapshot, or an unstamped PV, is a real half-finished
	// state rather than an impossible one.
	eventually(t, 5*time.Minute, fmt.Sprintf("the swap on LocalVolume/%s to complete", pvName),
		func(ctx context.Context) (bool, string, error) {
			var observed v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &observed); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if observed.Spec.Swap != nil && observed.Spec.Swap.CompletedAt != nil {
				volume = observed
				return true, "", nil
			}
			return false, fmt.Sprintf("%s; %s", swapSummary(&observed), recentEventsFor(ctx, pvName)), nil
		})

	if volume.Spec.Swap.Claim != nil {
		t.Errorf("spec.swap.claim is still populated after completedAt was set; the snapshot must " +
			"be cleared in the SAME Update, and LocalVolume is cluster-scoped while the " +
			"snapshot holds a tenant's PVC labels and annotations")
	}

	swapped, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the replacement PV: %v", err)
	}
	if _, ok := swapped.Annotations[annotationSwappedAt]; !ok {
		t.Errorf("the replacement PV carries no %s annotation; the migration runbook makes it one "+
			"of the four things 'done' means", annotationSwappedAt)
	}
	if swapped.Spec.CSI == nil || swapped.Spec.CSI.Driver != driverName {
		t.Fatalf("the PV named %s is not a CSI volume for %s (spec.csi=%v, spec.hostPath=%v, "+
			"spec.local=%v); legacySource (internal/policy/swap/evaluate.go) decides legacy-vs-"+
			"replacement on exactly this field pair", pvName, driverName,
			swapped.Spec.CSI, swapped.Spec.HostPath, swapped.Spec.Local)
	}
	if swapped.Spec.HostPath != nil || swapped.Spec.Local != nil {
		t.Errorf("the replacement PV still carries a legacy source (hostPath=%v local=%v) "+
			"alongside spec.csi", swapped.Spec.HostPath, swapped.Spec.Local)
	}
	if swapped.Spec.CSI.VolumeHandle != pvName {
		t.Errorf("spec.csi.volumeHandle = %q, want %q; ownedVolume (internal/node/csi/info.go) "+
			"resolves the handle with client.ObjectKey{Name: volumeID}, so any other value "+
			"makes every NodePublishVolume for this volume fail NotFound",
			swapped.Spec.CSI.VolumeHandle, pvName)
	}
	if swapped.UID == legacyPVUID {
		t.Errorf("the PV at %s still has the legacy object's UID %s; step 3b deletes it "+
			"and step 4 creates a new one under the same name", pvName, legacyPVUID)
	}
	// The data did not move, on the object as well as on disk: spec.path
	// is still the directory upstream created, which is what
	// NodePublishVolume bind-mounts (internal/node/csi/publish.go).
	if volume.Spec.Path != legacyPath {
		t.Errorf("spec.path = %q after the swap, want the legacy directory %q unchanged; a swap "+
			"that moves the path is not the no-data-movement operation this is meant to be",
			volume.Spec.Path, legacyPath)
	}

	// The claim, recreated and BOUND. This is the assertion envtest could
	// not make: it runs no binder, so BuildRecreatedClaim's reading of
	// the vendored binder was reasoning until this line executed.
	rebound, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the recreated PVC: %v", err)
	}
	if rebound.Status.Phase != corev1.ClaimBound {
		t.Fatalf("the recreated PVC %s/%s is %q, want Bound. The replacement PV's claimRef is "+
			"pre-bound with NO UID (BuildReplacement, internal/policy/swap/replacement.go) and "+
			"BuildRecreatedClaim sets spec.volumeName at create time; if this is Pending, that "+
			"pair does not close the loop against a real binder (spec.volumeName=%q)",
			namespace, claimName, rebound.Status.Phase, rebound.Spec.VolumeName)
	}
	if rebound.Spec.VolumeName != pvName {
		t.Errorf("the recreated PVC is bound to %q, want %q", rebound.Spec.VolumeName, pvName)
	}
	if rebound.UID == claimUIDBefore {
		t.Errorf("the PVC still has the original object's UID %s; step 3a deletes it and "+
			"step 5 recreates it from the snapshot", claimUIDBefore)
	}
	// complete() (internal/controller/swap/reconciler.go) refreshes this, and
	// ClaimRef.UID's own doc (api/v1alpha1/localvolume_types.go) calls it
	// "the ONLY evidence of who owned" a Retained volume once its PV is
	// gone -- so a stale value names an object that no longer exists.
	if volume.Spec.Claim == nil || volume.Spec.Claim.UID != string(rebound.UID) {
		t.Errorf("spec.claim = %v, want the recreated claim's UID %s", volume.Spec.Claim, rebound.UID)
	}

	// --- 8. Scale back up, also the operator's. ------
	scaleWorkload(t, namespace, workloadName, 1)
	csiPod := waitForWorkloadPod(t, namespace, workloadName)
	if csiPod == legacyPod {
		t.Fatalf("the pod after scaling up is still %s; scaling to zero did not replace it, so "+
			"the checksum below would be read through the ORIGINAL hostPath mount", legacyPod)
	}

	// --- 9. Checksum again, from inside the pod. ---------------------
	//
	// The pod is Running and this exec succeeds, which means kubelet mounted a PV whose
	// only source is spec.csi for this driver — and the kubelet's CSI plugin is the only
	// thing that can mount one. A matching checksum here is "this driver serves the
	// data", not merely "the data survived".
	checksumAfter := treeChecksum(t, namespace, csiPod)
	mountRootAfter := mountRootOf(t, namespace, csiPod, "/data")
	t.Logf("after the swap: tree checksum %s, /data mount root %q, pod %s -> %s",
		checksumAfter, mountRootAfter, legacyPod, csiPod)

	if checksumAfter != checksumBefore {
		t.Errorf("the tree checksum read through the CSI mount is %s, want %s -- byte-identical "+
			"to what the same command read through the legacy hostPath mount before the swap. "+
			"This is the silent data loss the migration e2e exists to catch",
			checksumAfter, checksumBefore)
	}
	// Per-file, so a failure says WHICH file rather than only that a
	// single hash moved. The manifest was written by writeLegacyTree
	// (adoption_test.go) before any of this existed.
	if stdout, stderr, err := shInPod(t, namespace, csiPod,
		"cd /data && md5sum -c manifest.md5"); err != nil {
		t.Errorf("md5sum -c FAILED through the new CSI mount: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}
	if mountRootAfter != mountRootBefore {
		t.Errorf("the /data mount root moved %q -> %q across the swap; the swap replaces "+
			"OBJECTS and never the data underneath them",
			mountRootBefore, mountRootAfter)
	}
	// Both roots being "/" would satisfy the comparison above while
	// proving nothing, so the shape is pinned once as well as compared.
	if want := "/" + legacyPath[strings.LastIndex(legacyPath, "/")+1:]; mountRootAfter != want {
		t.Errorf("the /data mount root is %q, want %q -- the directory upstream v0.0.31 created "+
			"at %s, still serving the volume after the swap", mountRootAfter, want, legacyPath)
	}
	// Writable, not merely readable: NodePublishVolume publishes
	// read-write for a RWO claim, and a read-only mount would pass every
	// checksum above.
	if stdout, stderr, err := shInPod(t, namespace, csiPod,
		"echo swapped > /data/after-swap && cat /data/after-swap"); err != nil ||
		!strings.Contains(stdout, "swapped") {
		t.Errorf("the workload cannot write through the CSI mount: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}

	// --- 10. The composition property. -------------------------
	//
	// Between steps 3a and 3b the legacy PV is Released and still carries upstream's
	// provisioned-by annotation, so legacy GC's watch predicate enqueues it and Evaluate
	// runs. The pool has been at legacyGCPolicy: Delete throughout, so the policy gate
	// is not what stops the collection.
	//
	// WHICH CONJUNCT STOPS IT IS measured here RATHER THAN ASSUMED, and it is not the
	// interlock: legacygc.Ours requires reclaimPolicy Delete, and step 1 has already
	// patched Retain, so Evaluate returns DispositionIgnore before reaching the
	// interlock at all.
	//
	// Both events are asserted absent and they mean different things. A LegacyCollecting
	// event is the collection this property prevents. An Adopted event is worse: it
	// could only be emitted if GC observed this PV Released while it still carried
	// Delete — the window capture()'s ordering says must never exist.
	pool := &v1alpha1.LocalVolumePool{}
	if err := crClient.Get(ctx, types.NamespacedName{Name: e2ePoolName}, pool); err != nil {
		t.Fatalf("re-reading pool %s after the swap: %v", e2ePoolName, err)
	}
	if pool.Spec.LegacyGCPolicy != v1alpha1.LegacyGCDelete {
		t.Fatalf("pool %s is at legacyGCPolicy %q after the swap, want %q; the assertions below "+
			"are vacuous under Retain, where GC declines on the policy gate whatever else is "+
			"true", e2ePoolName, pool.Spec.LegacyGCPolicy, v1alpha1.LegacyGCDelete)
	}

	events, err := clientset.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + pvName,
	})
	if err != nil {
		t.Fatalf("listing events for %s: %v", pvName, err)
	}
	for i := range events.Items {
		event := &events.Items[i]
		switch event.Reason {
		case reasonLegacyCollecting:
			t.Errorf("legacy GC emitted %s on %s: %q. Under legacyGCPolicy Delete the only "+
				"thing between this volume's directory and a recursive delete is legacygc.Ours' "+
				"reclaimPolicy conjunct (internal/policy/legacygc/evaluate.go), backed by the "+
				"RefusalAdopted interlock; one of them failed",
				reasonLegacyCollecting, pvName, event.Message)
		case refusalGCAdopted:
			t.Errorf("legacy GC emitted %s on %s: %q. Reaching the interlock at all means "+
				"legacygc.Ours returned true, so this PV was observed Released while it still "+
				"carried reclaimPolicy Delete -- the window capture() (internal/controller/swap/"+
				"reconciler.go) verifies Retain before writing spec.swap in order to close. "+
				"The data survived only because the interlock caught it second",
				refusalGCAdopted, pvName, event.Message)
		}
	}
	// The LocalVolume is still the adopted record and not a legacy-GC cleanup
	// record. legacygc's reconciler replaces neither, but a collection
	// that had run would have created one under this same name --
	// LocalVolume.Name == PersistentVolume.Name is an invariant.
	var survivor v1alpha1.LocalVolume
	if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &survivor); err != nil {
		t.Fatalf("re-reading LocalVolume %s after the swap: %v", pvName, err)
	}
	if survivor.Spec.LegacyCleanup {
		t.Errorf("LocalVolume %s is a legacy-GC cleanup record after the swap; its directory is "+
			"being erased rather than served", pvName)
	}
}

// --- helpers -------------------------------------------------------

// swapWorkload builds the Deployment the operator scales down and back up.
func swapWorkload(namespace, name, claimName string) *appsv1.Deployment {
	replicas := int32(1)
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       consumer(namespace, name, claimName).Spec,
			},
		},
	}
}

// scaleWorkload sets a Deployment's replica count, the way
// the migration runbook tells an operator to.
func scaleWorkload(t *testing.T, namespace, name string, replicas int32) {
	t.Helper()
	patch := fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas)
	if _, err := clientset.AppsV1().Deployments(namespace).Patch(
		context.Background(), name, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("scaling Deployment %s/%s to %d: %v", namespace, name, replicas, err)
	}
}

// waitForWorkloadPod blocks until exactly one pod of the Deployment is Running and
// returns its name. Separate from waitForRunning, which takes a pod NAME: a
// Deployment's pod name is generated and changes across the scale-up.
func waitForWorkloadPod(t *testing.T, namespace, name string) string {
	t.Helper()

	var found string
	eventually(t, 5*time.Minute, fmt.Sprintf("one Running pod for Deployment %s/%s", namespace, name),
		func(ctx context.Context) (bool, string, error) {
			pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=" + name,
			})
			if err != nil {
				return false, fmt.Sprintf("listing pods: %v", err), nil
			}
			var running []string
			var states []string
			for i := range pods.Items {
				pod := &pods.Items[i]
				states = append(states, fmt.Sprintf("%s=%s", pod.Name, pod.Status.Phase))
				if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp.IsZero() {
					running = append(running, pod.Name)
				}
			}
			if len(running) == 1 {
				found = running[0]
				return true, "", nil
			}
			// The events on the PVC carry the real reason a CSI volume
			// did not mount, which is the message a reader needs when
			// step 8 is the step that failed.
			claimEvents, _ := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
			var reasons []string
			for i := range claimEvents.Items {
				event := &claimEvents.Items[i]
				if event.Type == corev1.EventTypeWarning {
					reasons = append(reasons, event.InvolvedObject.Name+"/"+event.Reason+": "+event.Message)
				}
			}
			return false, fmt.Sprintf("pods=%v nodeTaints=%s warnings=%v", states, nodeTaints(ctx), reasons), nil
		})
	return found
}

// waitForNoWorkloadPods blocks until the Deployment has no pods left.
func waitForNoWorkloadPods(t *testing.T, namespace, name string) {
	t.Helper()

	eventually(t, 5*time.Minute, fmt.Sprintf("Deployment %s/%s to have no pods", namespace, name),
		func(ctx context.Context) (bool, string, error) {
			pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=" + name,
			})
			if err != nil {
				return false, fmt.Sprintf("listing pods: %v", err), nil
			}
			if len(pods.Items) == 0 {
				return true, "", nil
			}
			var states []string
			for i := range pods.Items {
				states = append(states, fmt.Sprintf("%s=%s(deleting=%t)", pods.Items[i].Name,
					pods.Items[i].Status.Phase, !pods.Items[i].DeletionTimestamp.IsZero()))
			}
			return false, fmt.Sprintf("pods still present: %v", states), nil
		})
}

// treeChecksum hashes writeLegacyTree's three regular files FROM INSIDE THE POD.
// The files are NAMED rather than walked: the fixture also lays down a FIFO, and
// md5sum on a FIFO with no writer blocks forever, so a `find` here would hang this
// test rather than fail it.
func treeChecksum(t *testing.T, namespace, pod string) string {
	t.Helper()

	const script = `cd /data && md5sum tree/a.bin tree/b.bin tree/sub/c.bin | md5sum | cut -d' ' -f1`
	stdout, stderr, err := shInPod(t, namespace, pod, script)
	if err != nil {
		t.Fatalf("checksumming the tree inside pod %s/%s: %v\nstdout: %s\nstderr: %s",
			namespace, pod, err, stdout, stderr)
	}
	sum := strings.TrimSpace(stdout)
	// Checked, because an empty or truncated digest compares equal to
	// another empty one and would make step 9's central assertion pass
	// against two failed commands.
	if len(sum) != 32 {
		t.Fatalf("the checksum read inside pod %s/%s is %q, want 32 hex characters\nstderr: %s",
			namespace, pod, sum, stderr)
	}
	return sum
}

// mountRootOf returns the mount ROOT of the filesystem mounted at mountPoint, as the
// container sees it: field 4 of /proc/self/mountinfo, which for a bind mount is the
// subdirectory of the source filesystem that was bound.
func mountRootOf(t *testing.T, namespace, pod, mountPoint string) string {
	t.Helper()

	script := fmt.Sprintf("awk '$5 == %q { print $4 }' /proc/self/mountinfo", mountPoint)
	stdout, stderr, err := shInPod(t, namespace, pod, script)
	if err != nil {
		t.Fatalf("reading the mount root of %s inside pod %s/%s: %v\nstdout: %s\nstderr: %s",
			mountPoint, namespace, pod, err, stdout, stderr)
	}
	root := strings.TrimSpace(stdout)
	if root == "" {
		t.Fatalf("nothing is mounted at %s inside pod %s/%s; /proc/self/mountinfo had no line "+
			"whose mount point is %s", mountPoint, namespace, pod, mountPoint)
	}
	// A pod mid-rollout can have the path listed twice; a single value is
	// what the comparison in step 9 is about.
	if strings.Contains(root, "\n") {
		t.Fatalf("%s is mounted more than once inside pod %s/%s: %q",
			mountPoint, namespace, pod, root)
	}
	return root
}

// recreateStorageClassUnderCSI deletes the legacy StorageClass and recreates it under
// THIS driver's provisioner, keeping the name.
func recreateStorageClassUnderCSI(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()

	existing, err := clientset.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading StorageClass %s before recreating it: %v", name, err)
	}
	if existing.Provisioner != provisionerLocalPath {
		t.Fatalf("StorageClass %s names provisioner %q, want %q; this step is a "+
			"delete-and-recreate and there is nothing legacy here to replace",
			name, existing.Provisioner, provisionerLocalPath)
	}

	if err := clientset.StorageV1().StorageClasses().
		Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting legacy StorageClass %s: %v", name, err)
	}
	eventually(t, time.Minute, fmt.Sprintf("StorageClass %s to be gone", name),
		func(ctx context.Context) (bool, string, error) {
			_, err := clientset.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err), nil
			}
			return false, "still present", nil
		})

	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingWaitForFirstConsumer
	expansion := true
	recreated := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: name},
		Provisioner: driverName,
		// Mirrors deploy/charts/local-volume-csi/templates/storageclass.yaml,
		// which is what a real operator's `helm upgrade` step
		// renders. WaitForFirstConsumer in particular is this driver's hard
		// guarantee and that template's own comment says so.
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
		AllowVolumeExpansion: &expansion,
		Parameters:           map[string]string{"pool": e2ePoolName},
	}
	if _, err := clientset.StorageV1().StorageClasses().
		Create(ctx, recreated, metav1.CreateOptions{}); err != nil {
		t.Fatalf("recreating StorageClass %s under provisioner %s: %v", name, driverName, err)
	}

	observed, err := clientset.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading StorageClass %s back after recreating it: %v", name, err)
	}
	if observed.Provisioner != driverName {
		t.Fatalf("StorageClass %s reports provisioner %q after recreation, want %q",
			name, observed.Provisioner, driverName)
	}
}

// waitForWarningEvent blocks until a Warning event with the given Reason exists on any
// object named name.
func waitForWarningEvent(t *testing.T, name, reason string, timeout time.Duration) *corev1.Event {
	t.Helper()

	var found *corev1.Event
	eventually(t, timeout, fmt.Sprintf("a Warning/%s event on %s", reason, name),
		func(ctx context.Context) (bool, string, error) {
			events, err := clientset.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + name,
			})
			if err != nil {
				return false, fmt.Sprintf("listing events: %v", err), nil
			}
			var seen []string
			for i := range events.Items {
				event := &events.Items[i]
				seen = append(seen, fmt.Sprintf("%s/%s/%s",
					event.InvolvedObject.Kind, event.Type, event.Reason))
				if event.Type == corev1.EventTypeWarning && event.Reason == reason {
					found = event
					return true, "", nil
				}
			}
			return false, fmt.Sprintf("events so far: %v", seen), nil
		})
	return found
}

// recentEventsFor renders every event on an object of this name as
// "Kind/Type/Reason xN", for eventually's last-observed line. This layer is the
// slowest to debug and a stalled swap is its hardest case: "spec.swap is set, last
// event ClaimInUse x9" ends an investigation that "timed out" would only begin.
func recentEventsFor(ctx context.Context, name string) string {
	events, err := clientset.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + name,
	})
	if err != nil {
		return fmt.Sprintf("events unavailable: %v", err)
	}
	if len(events.Items) == 0 {
		return "no events on " + name
	}
	var rendered []string
	for i := range events.Items {
		event := &events.Items[i]
		rendered = append(rendered, fmt.Sprintf("%s/%s/%s x%d",
			event.InvolvedObject.Kind, event.Type, event.Reason, event.Count))
	}
	return "events: " + strings.Join(rendered, ", ")
}

// swapSummary renders spec.swap for eventually's last-observed line.
func swapSummary(volume *v1alpha1.LocalVolume) string {
	if volume.Spec.Swap == nil {
		return fmt.Sprintf("spec.swap is nil (phase=%s, provenance=%s)",
			volume.Status.Phase, volume.Spec.Provenance)
	}
	return fmt.Sprintf("spec.swap: requestedAt=%s completedAt=%v snapshot=%t formerPVUID=%s "+
		"reclaimPolicy=%s (phase=%s)",
		volume.Spec.Swap.RequestedAt.Format(time.RFC3339), volume.Spec.Swap.CompletedAt,
		volume.Spec.Swap.Claim != nil, volume.Spec.Swap.FormerPVUID,
		volume.Spec.Swap.ReclaimPolicy, volume.Status.Phase)
}

// releaseSwappedVolume tears the scenario down from WHICHEVER state it reached, which
// is why it is not releaseLegacyVolume.
func releaseSwappedVolume(t *testing.T, namespace, workloadName, claimName string) {
	t.Helper()
	ctx := context.Background()

	// Re-read rather than passed in, so this still works when the test
	// failed before the claim ever bound.
	var pvName string
	if pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{}); err == nil {
		pvName = pvc.Spec.VolumeName
	}

	// STOP THE RECONCILER FIRST, before deleting anything, whenever a swap is still in
	// flight. Measured on the run that found this package's requeue bug: deleting the
	// PVC moved the legacy PV to Released — a watched change — so the reconciler woke,
	// read the "claim gone, PV present" row, and drove the sequence to completion,
	// recreating the claim this function had just deleted.
	if pvName != "" {
		var inflight v1alpha1.LocalVolume
		if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &inflight); err == nil &&
			inflight.Spec.Swap != nil && inflight.Spec.Swap.CompletedAt == nil {
			t.Logf("LocalVolume %s still has a swap in flight (%s); disarming it before tearing "+
				"down, so the reconciler does not recreate what this function deletes",
				pvName, swapSummary(&inflight))
			unannotate := fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, annotationSwap)
			if _, err := clientset.CoreV1().PersistentVolumes().Patch(
				ctx, pvName, types.MergePatchType, []byte(unannotate), metav1.PatchOptions{},
			); err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("removing %s from PersistentVolume %s: %v", annotationSwap, pvName, err)
			}
			if err := crClient.Patch(ctx, &inflight,
				client.RawPatch(types.MergePatchType, []byte(`{"spec":{"swap":null}}`))); err != nil {
				t.Errorf("clearing spec.swap on LocalVolume %s: %v", pvName, err)
			}
		}
	}

	if err := clientset.AppsV1().Deployments(namespace).
		Delete(ctx, workloadName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting Deployment %s/%s: %v", namespace, workloadName, err)
	}
	// The pods, not merely the Deployment: kubernetes.io/pvc-protection
	// keeps the claim alive while a pod references it, so deleting the
	// PVC below with a pod still up simply hangs.
	pollUntil(t, 2*time.Minute, fmt.Sprintf("pods of %s/%s to be gone", namespace, workloadName),
		func(ctx context.Context) (bool, string) {
			pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=" + workloadName,
			})
			if err != nil {
				return false, fmt.Sprintf("listing pods: %v", err)
			}
			if len(pods.Items) == 0 {
				return true, ""
			}
			return false, fmt.Sprintf("%d pod(s) remain", len(pods.Items))
		})

	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Delete(ctx, claimName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting PersistentVolumeClaim %s/%s: %v", namespace, claimName, err)
	}
	// Waited for, not fired and forgotten. A claim that comes BACK here
	// is the disarm above having failed, and saying so by name beats the
	// three-minute wait on a PersistentVolume that silently went back to
	// Bound, which is how this was diagnosed the first time.
	pollUntil(t, 2*time.Minute, fmt.Sprintf("PersistentVolumeClaim %s/%s to be gone", namespace, claimName),
		func(ctx context.Context) (bool, string) {
			claim, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
				Get(ctx, claimName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err)
			}
			return false, fmt.Sprintf("phase=%s uid=%s deletionTimestamp=%v",
				claim.Status.Phase, claim.UID, claim.DeletionTimestamp)
		})

	if pvName == "" {
		return
	}
	// A bounded wait first: after a SUCCESSFUL swap the replacement PV carries reclaim
	// policy Delete and this driver's provisioned-by annotation, so external-provisioner
	// issues DeleteVolume and the whole chain unwinds natively. That is worth waiting
	// for rather than pre-empting.
	gone := false
	pollUntil(t, 2*time.Minute, fmt.Sprintf("PersistentVolume %s to be reclaimed", pvName),
		func(ctx context.Context) (bool, string) {
			pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				gone = true
				return true, ""
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err)
			}
			return false, fmt.Sprintf("phase=%s reclaimPolicy=%s",
				pv.Status.Phase, pv.Spec.PersistentVolumeReclaimPolicy)
		})
	if !gone {
		// Retain, or a run that failed before the swap finished. Deleting
		// the PV frees nothing on disk by itself -- the LocalVolume
		// delete below is what runs the node agent's release path -- but
		// it is what unblocks that delete, since ValidateDelete refuses
		// while the same-named PV is still Bound.
		if err := clientset.CoreV1().PersistentVolumes().
			Delete(ctx, pvName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("deleting PersistentVolume %s by hand: %v", pvName, err)
		}
		pollUntil(t, 2*time.Minute, fmt.Sprintf("PersistentVolume %s to be gone", pvName),
			func(ctx context.Context) (bool, string) {
				pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, fmt.Sprintf("getting it: %v", err)
				}
				return false, fmt.Sprintf("phase=%s finalizers=%v", pv.Status.Phase, pv.Finalizers)
			})
	}

	volume := &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}
	if err := crClient.Delete(ctx, volume); err != nil && !apierrors.IsNotFound(err) {
		// The in-flight guard. Clearing spec.swap is the escape
		// the runbook documents, and it is safe here only because the
		// test is over and the objects it names are already gone.
		t.Logf("deleting LocalVolume %s was refused (%v); clearing spec.swap and retrying, "+
			"which is the documented escape in https://localvolume.k8s.maxf.dev/docs/runbooks/migration/", pvName, err)
		if err := crClient.Patch(ctx, volume,
			client.RawPatch(types.MergePatchType, []byte(`{"spec":{"swap":null}}`))); err != nil {
			t.Errorf("clearing spec.swap on LocalVolume %s: %v", pvName, err)
		}
		if err := crClient.Delete(ctx, volume); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("deleting LocalVolume %s after clearing spec.swap: %v", pvName, err)
		}
	}
	pollUntil(t, 2*time.Minute, fmt.Sprintf("LocalVolume %s to be gone", pvName),
		func(ctx context.Context) (bool, string) {
			var observed v1alpha1.LocalVolume
			err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &observed)
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err)
			}
			return false, fmt.Sprintf("phase=%s finalizers=%v",
				observed.Status.Phase, observed.GetFinalizers())
		})
}
