//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Every string below that an OPERATOR would also type or grep for is a
// LITERAL, not an import of the package that defines it -- the same
// choice adoption_test.go makes for annotationAdopt and
// refusalPathOutsideEveryPool, and for the same reason: importing
// internal/policy/enforcement's or internal/controller/grow's constants would
// let a rename of an operator-facing string sail through this suite
// green while every runbook that documents it stopped working.
const (
	// enforcementLabel is internal/policy/enforcement.Label.
	enforcementLabel = "localvolume.k8s.maxf.dev/enforcement"
	// policyGrowToActual is internal/policy/enforcement.PolicyGrowToActual.
	policyGrowToActual = "GrowToActual"

	// eventReasonStorageClassNotExpandable is
	// internal/controller/grow's reasonStorageClassNotExpandable.
	eventReasonStorageClassNotExpandable = "StorageClassNotExpandable"
)

// TestEnforceALegacyVolumeWithoutRestartingItsWorkload is the migration suite's
// migration scenario, ENFORCE half: The adoption_test.go
// proves a legacy volume can be adopted with zero downtime; this proves
// the same volume can be walked all the way to a live, kernel-held
// quota, ALSO with zero downtime, against real upstream
// local-path-provisioner, a real k3s VM and a real XFS mount -- the one
// environment none of the envtest or fake-backed layers could
// reach.
func TestEnforceALegacyVolumeWithoutRestartingItsWorkload(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-enforce"
	const podName = "legacy-enforce-writer"

	// A SMALL request, deliberately: legacyRequestBytes is the runbook's
	// own worked example
	// (https://localvolume.k8s.maxf.dev/docs/runbooks/migration/,
	// "The rounding gotcha"), picked so the GrowToActual arithmetic below lands
	// unambiguously rather than near some rounding boundary this test
	// would then have to reason about.
	const legacyRequestBytes = 100 * mebibyte
	// writtenBytes is comfortably PAST legacyRequestBytes -- upstream
	// applies no quota at all, so this write simply succeeds, which is
	// the point: it is what makes this PVC's "request" nominal rather
	// than enforced the moment it is adopted.
	const writtenBytes = 150 * mebibyte

	// --- 1. A legacy volume, over-full relative to its own request. ---
	pvc := legacyClaim(namespace, claimName, legacyStorageClass)
	pvc.Spec.Resources.Requests[corev1.ResourceStorage] =
		*resource.NewQuantity(legacyRequestBytes, resource.BinarySI)
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy PVC: %v", err)
	}
	// Registered before the pod exists and BEFORE newNamespace's own
	// cleanup runs (t.Cleanup is LIFO) -- see releaseLegacyVolume's doc
	// comment in adoption_test.go for why this ordering is load-bearing.
	t.Cleanup(func() { releaseLegacyVolume(t, namespace, podName, claimName) })

	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, podName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy workload: %v", err)
	}
	before := waitForRunning(t, namespace, podName)

	// The zero-downtime baseline, captured before ANYTHING in this test
	// touches the volume -- restartCount alone cannot distinguish "never
	// restarted" from "a replacement pod that also reads 0", so the UID
	// travels with it. See step 8 at the bottom of this function.
	restartsBefore := restartCount(before)
	uidBefore := before.UID

	if stdout, stderr, err := shInPod(t, namespace, podName,
		fmt.Sprintf("dd if=/dev/urandom of=/data/over-request.bin bs=1M count=%d conv=fsync",
			writtenBytes/mebibyte)); err != nil {
		t.Fatalf("writing %d bytes into a %d-byte legacy PVC: %v\nstdout: %s\nstderr: %s",
			writtenBytes, legacyRequestBytes, err, stdout, stderr)
	}

	pvcBound, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the bound legacy PVC: %v", err)
	}
	if pvcBound.Spec.VolumeName == "" {
		t.Fatalf("the legacy PVC is not bound; upstream provisioned nothing")
	}
	pvName := pvcBound.Spec.VolumeName

	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, annotationAdopt)
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("annotating PV %s for adoption: %v", pvName, err)
	}

	// --- 2. Wait for Ready: the walk (and so the usage figure the ------
	// rest of this test depends on) is final.
	var volume v1alpha1.LocalVolume
	eventually(t, 3*time.Minute, fmt.Sprintf("LocalVolume/%s to be Ready after adoption", pvName),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if volume.Status.Phase == v1alpha1.VolumePhaseReady {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s usedBytes=%d stampCursor=%q",
				volume.Status.Phase, volume.Status.UsedBytes, volume.Status.StampCursor), nil
		})

	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Fatalf("spec.provenance = %q, want %q", volume.Spec.Provenance, v1alpha1.ProvenanceAdopted)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Fatalf("spec.quotaMode = %q, want %q; adoption must not start enforcing",
			volume.Spec.QuotaMode, v1alpha1.QuotaModeAccount)
	}
	if volume.Spec.RequestedBytes != legacyRequestBytes {
		t.Fatalf("spec.requestedBytes = %d, want the PVC's own %d verbatim",
			volume.Spec.RequestedBytes, legacyRequestBytes)
	}
	if volume.Status.UsedBytes <= legacyRequestBytes {
		t.Fatalf("status.usedBytes = %d, want it to exceed spec.requestedBytes (%d) -- this "+
			"test needs a volume genuinely over its own request, or every refusal below is "+
			"exercising nothing", volume.Status.UsedBytes, legacyRequestBytes)
	}
	t.Logf("adopted: usedBytes=%d requestedBytes=%d projectID=%d",
		volume.Status.UsedBytes, volume.Spec.RequestedBytes, volume.Status.ProjectID)

	// --- 3. Direct Enforce is refused, naming the shortfall. ----------
	//
	// Read fresh, immediately before the patch: nothing between step 2
	// and here writes any more data, and the node agent's own idle
	// resync is a genuine no-op that touches neither usedBytes nor the
	// object's resourceVersion (measured against this VM --
	// see step 5 below, where the SAME measurement has a second,
	// load-bearing consequence), so this figure is not racing anything.
	if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
		t.Fatalf("re-reading the adopted volume before the Enforce patch: %v", err)
	}
	shortfallBytes := volume.Status.UsedBytes - volume.Spec.RequestedBytes
	if shortfallBytes <= 0 {
		t.Fatalf("usedBytes=%d requestedBytes=%d: no shortfall to test against",
			volume.Status.UsedBytes, volume.Spec.RequestedBytes)
	}

	enforcePatch := []byte(`{"spec":{"quotaMode":"Enforce"}}`)
	err = crClient.Patch(ctx,
		&v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}},
		client.RawPatch(types.MergePatchType, enforcePatch))
	if err == nil {
		t.Fatalf("patching quotaMode=Enforce on volume %s SUCCEEDED while it holds %d bytes "+
			"more than its request; the admission guard did not refuse an unsafe transition "+
			"", pvName, shortfallBytes)
	}
	// THE assertion for this step: the message names the SHORTFALL, not
	// merely "refused". internal/policy/enforcement/evaluate.go's
	// RefusalUsageExceedsRequest formats it as "the volume holds %d
	// bytes more than spec.requestedBytes" -- checked against the exact
	// figure computed above, not merely for the word "refused", so a
	// regression that refuses for the wrong reason (or reports the wrong
	// number) fails here rather than passing on a coincidental non-nil
	// error.
	wantShortfall := fmt.Sprintf("%d bytes more than spec.requestedBytes", shortfallBytes)
	if !strings.Contains(err.Error(), wantShortfall) {
		t.Fatalf("Enforce was refused (correct), but the message does not name the shortfall "+
			"(want %q): %v", wantShortfall, err)
	}
	t.Logf("Enforce correctly refused: %v", err)

	// Inert: quotaMode did not move.
	if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
		t.Fatalf("re-reading the volume after the refused Enforce patch: %v", err)
	}
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Fatalf("spec.quotaMode = %q after a REFUSED patch, want it unchanged at %q",
			volume.Spec.QuotaMode, v1alpha1.QuotaModeAccount)
	}

	// --- 4. GrowToActual is ALSO refused: the legacy class forbids ----
	// expansion, and NO fixture change was needed to prove it.
	//
	// test/e2e/testdata/local-path-provisioner.yaml's local-path-legacy
	// StorageClass (installLegacyProvisioner's fixture, byte-identical
	// to upstream apart from its four declared deviations) sets no
	// allowVolumeExpansion field at all, which is upstream's own,
	// unmodified shape -- so this half of the scenario needs nothing
	// this test's setup does not already have.
	labelPatch := fmt.Sprintf(`{"metadata":{"labels":{%q:%q}}}`, enforcementLabel, policyGrowToActual)
	if err := crClient.Patch(ctx,
		&v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}},
		client.RawPatch(types.MergePatchType, []byte(labelPatch))); err != nil {
		t.Fatalf("labelling volume %s for GrowToActual: %v", pvName, err)
	}

	var refusal *corev1.Event
	eventually(t, 2*time.Minute,
		fmt.Sprintf("a Warning/%s event on LocalVolume %s", eventReasonStorageClassNotExpandable, pvName),
		func(ctx context.Context) (bool, string, error) {
			// NamespaceAll: LocalVolume is cluster-scoped, and events on a
			// cluster-scoped object land in `default` by the recorder's
			// own convention (adoption_test.go's refusal test already
			// established this).
			events, err := clientset.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=" + pvName,
			})
			if err != nil {
				return false, fmt.Sprintf("listing events: %v", err), nil
			}
			var seen []string
			for i := range events.Items {
				event := &events.Items[i]
				seen = append(seen, event.Type+"/"+event.Reason)
				if event.Type == corev1.EventTypeWarning && event.Reason == eventReasonStorageClassNotExpandable {
					refusal = event
					return true, "", nil
				}
			}
			return false, fmt.Sprintf("events on the volume so far: %v", seen), nil
		})
	if !strings.Contains(refusal.Message, "allowVolumeExpansion") {
		t.Fatalf("GrowToActual's refusal event does not name allowVolumeExpansion: %q", refusal.Message)
	}
	t.Logf("GrowToActual correctly refused: %s", refusal.Message)

	// Changed NOTHING AT ALL -- not the PVC, not the volume -- and the
	// label is RETAINED, so a retry after the StorageClass fix needs no
	// re-labelling. This is the exact property the refuse-whole-transition shape and
	// the migration runbook both promise.
	if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
		t.Fatalf("re-reading the volume after the refused GrowToActual: %v", err)
	}
	if volume.Spec.RequestedBytes != legacyRequestBytes {
		t.Fatalf("spec.requestedBytes = %d after a REFUSED GrowToActual, want it unchanged at %d",
			volume.Spec.RequestedBytes, legacyRequestBytes)
	}
	if got := volume.Labels[enforcementLabel]; got != policyGrowToActual {
		t.Fatalf("the %s label reads %q after a REFUSED GrowToActual, want it RETAINED at %q "+
			"(a retry after fixing the StorageClass must need no re-labelling)",
			enforcementLabel, got, policyGrowToActual)
	}
	pvcAfterRefusal, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the PVC after the refused GrowToActual: %v", err)
	}
	if got := pvcAfterRefusal.Spec.Resources.Requests[corev1.ResourceStorage]; got.Value() != legacyRequestBytes {
		t.Fatalf("PVC requests.storage = %s after a REFUSED GrowToActual, want it unchanged at %d bytes",
			got.String(), legacyRequestBytes)
	}

	// --- 5. Fix the class; both requests grow -- with NO nudge. --------
	//
	// No relabel, no annotation bump, nothing touching the LocalVolume
	// at all: the operator's real path is exactly the `kubectl patch
	// storageclass` the refusal event in step 4 named, and then a wait.
	//
	// Identical status updates emit no watch event, so recovery must not depend on one.
	scPatch := []byte(`{"allowVolumeExpansion":true}`)
	if _, err := clientset.StorageV1().StorageClasses().Patch(
		ctx, legacyStorageClass, types.MergePatchType, scPatch, metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("patching StorageClass %s to allow expansion: %v", legacyStorageClass, err)
	}

	var grown v1alpha1.LocalVolume
	eventually(t, 2*time.Minute, fmt.Sprintf("LocalVolume/%s to be grown by GrowToActual", pvName),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &grown); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if grown.Spec.RequestedBytes > legacyRequestBytes {
				return true, "", nil
			}
			return false, fmt.Sprintf("requestedBytes still %d, label=%q",
				grown.Spec.RequestedBytes, grown.Labels[enforcementLabel]), nil
		})

	// THE PROPERTY, not a hardcoded byte count reverse-engineered from a
	// run: GrowHeadroomBytes rounds usedBytes up to the next whole GiB
	// and then adds one FURTHER whole GiB (the
	// exact worked example this test's legacyRequestBytes/writtenBytes
	// were chosen to match is the "100 MiB volume... rounds up to 1 GiB
	// and then adds one further GiB, landing at 2 GiB" example in
	// https://localvolume.k8s.maxf.dev/docs/runbooks/migration/).
	if grown.Spec.RequestedBytes%gibibyte != 0 {
		t.Fatalf("grown spec.requestedBytes = %d is not a whole number of GiB", grown.Spec.RequestedBytes)
	}
	if margin := grown.Spec.RequestedBytes - volume.Status.UsedBytes; margin < gibibyte {
		t.Fatalf("grown spec.requestedBytes = %d covers usedBytes=%d with only %d bytes of "+
			"margin, want at least a whole GiB of headroom",
			grown.Spec.RequestedBytes, volume.Status.UsedBytes, margin)
	}
	t.Logf("GrowToActual grew requestedBytes %d -> %d (usedBytes was %d)",
		legacyRequestBytes, grown.Spec.RequestedBytes, volume.Status.UsedBytes)

	grownPVC, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the PVC after GrowToActual: %v", err)
	}
	if got := grownPVC.Spec.Resources.Requests[corev1.ResourceStorage]; got.Value() != grown.Spec.RequestedBytes {
		t.Fatalf("PVC requests.storage = %s (%d bytes), want it to match the grown "+
			"spec.requestedBytes exactly (%d bytes) -- GrowToActual must keep the PVC and the "+
			"volume in agreement", got.String(), got.Value(), grown.Spec.RequestedBytes)
	}
	if _, present := grown.Labels[enforcementLabel]; present {
		t.Fatalf("the %s label is still present after a SUCCESSFUL GrowToActual, want it cleared",
			enforcementLabel)
	}

	// --- 6. Enforce is now admitted. -----------------------------------
	if err := crClient.Patch(ctx,
		&v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}},
		client.RawPatch(types.MergePatchType, enforcePatch)); err != nil {
		t.Fatalf("patching quotaMode=Enforce SUCCEEDED to grow to %d bytes but was refused: %v",
			grown.Spec.RequestedBytes, err)
	}

	var enforced v1alpha1.LocalVolume
	eventually(t, 2*time.Minute, fmt.Sprintf("LocalVolume/%s to have applied the Enforce quota", pvName),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &enforced); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if enforced.Spec.QuotaMode == v1alpha1.QuotaModeEnforce &&
				enforced.Status.AppliedQuotaBytes == grown.Spec.RequestedBytes {
				return true, "", nil
			}
			var readyMsg string
			for _, c := range enforced.Status.Conditions {
				if c.Type == "Ready" {
					readyMsg = fmt.Sprintf("Ready=%s reason=%s message=%q", c.Status, c.Reason, c.Message)
				}
			}
			return false, fmt.Sprintf("quotaMode=%s appliedQuotaBytes=%d (want %d); %s",
				enforced.Spec.QuotaMode, enforced.Status.AppliedQuotaBytes, grown.Spec.RequestedBytes,
				readyMsg), nil
		})
	t.Logf("Enforce admitted: appliedQuotaBytes=%d appliedInodeLimit=%d",
		enforced.Status.AppliedQuotaBytes, enforced.Status.AppliedInodeLimit)

	// --- 7. The KERNEL holds it -- asked directly, not via our status. -
	//
	// Reading status.appliedQuotaBytes back (just done, above) only
	// proves this driver can echo what it wrote. xfs_quota is upstream's
	// own reference tool, run on the node itself, reading the live
	// quotactl(2) state -- the same reasoning adoption applied when
	// it cross-checked stamping's accounting against `du -s`.
	report := xfsQuotaReportOnNode(t, e2ePoolPath)
	t.Logf("xfs_quota -x -c 'report -p' %s:\n%s", e2ePoolPath, report)

	hardBytes, found := projectHardLimitBytes(report, pvName, enforced.Status.ProjectID)
	if !found {
		t.Fatalf("volume %s (projectID=%d) does not appear in the node's own xfs_quota report "+
			"at all:\n%s", pvName, enforced.Status.ProjectID, report)
	}
	if hardBytes != enforced.Spec.RequestedBytes {
		t.Fatalf("the KERNEL reports bhard=%d for project %d, but the current request is %d "+
			"bytes -- status.appliedQuotaBytes may say the right thing while the syscall that "+
			"was supposed to apply it silently did not:\n%s",
			hardBytes, enforced.Status.ProjectID, enforced.Spec.RequestedBytes, report)
	}
	if hardBytes != enforced.Status.AppliedQuotaBytes {
		t.Fatalf("the kernel's bhard=%d disagrees with status.appliedQuotaBytes=%d for the same "+
			"volume -- our own status is not describing reality:\n%s",
			hardBytes, enforced.Status.AppliedQuotaBytes, report)
	}

	// Behavioural corroboration, cheap and in-budget: a write comfortably
	// under the new limit must still succeed. This is not redundant with
	// the xfs_quota report above -- it is the difference between "the
	// kernel HOLDS a number" and "the kernel APPLIES it to this
	// project's actual files", and it costs one more small write rather
	// than filling the volume to prove the ENOSPC half (already covered,
	// against a Native volume, by TestPodWritingPastItsQuotaGetsENOSPC-
	// WhileThePoolHasSpace in quota_test.go).
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"dd if=/dev/urandom of=/data/after-enforce.bin bs=1M count=10 conv=fsync"); err != nil {
		t.Fatalf("a 10MiB write comfortably under the new %d-byte limit failed: %v\n"+
			"stdout: %s\nstderr: %s", enforced.Spec.RequestedBytes, err, stdout, stderr)
	}

	// --- 8. The workload never restarted. -------------------------------
	//
	// The whole scenario above -- adoption, two refusals, a StorageClass
	// patch, a grow, and a transition into live kernel enforcement --
	// happened around a pod that mounted its volume once, at the very
	// top of this test, and never again.
	after, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the workload after enforcement: %v", err)
	}
	if after.Status.Phase != corev1.PodRunning {
		t.Errorf("the workload is %s after enforcement, want Running", after.Status.Phase)
	}
	if after.UID != uidBefore {
		t.Fatalf("the pod's UID changed %s -> %s across this scenario, so this is not the "+
			"workload that was running at the start; restartCount below would read 0 on the "+
			"replacement and compare equal", uidBefore, after.UID)
	}
	if got := restartCount(after); got != restartsBefore {
		t.Errorf("restartCount went %d -> %d across adoption, two refusals, a grow and a live "+
			"quota transition; the Tier 1 claim is that none of this costs a restart",
			restartsBefore, got)
	}
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"echo still-writable > /data/marker && cat /data/marker"); err != nil ||
		!strings.Contains(stdout, "still-writable") {
		t.Errorf("the pod cannot write after enforcement: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
}

// projectHardLimitBytes finds the Hard-limit column for one project in
// `xfs_quota -x -c 'report -p'` output, keyed by NAME OR by "#<id>".
func projectHardLimitBytes(report, projectName string, projectID uint32) (bytes int64, found bool) {
	idTag := fmt.Sprintf("#%d", projectID)
	for _, line := range strings.Split(report, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[0] != projectName && fields[0] != idTag {
			continue
		}
		hardKiB, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			continue
		}
		return hardKiB * 1024, true
	}
	return 0, false
}
