//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// kube-controller-manager drives the PV through retention, rebind and reclaim.
func TestRetainedVolumeSurvivesRebindAndIsReclaimedByDeletingTheLocalVolume(t *testing.T) {
	ctx := context.Background()
	namespace := newNamespace(t)
	const firstClaim, secondClaim = "keep-me", "keep-me-again"

	// --- 1. Bind, write, checksum, patch Retain. ----------------------
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, claim(namespace, firstClaim), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the first PVC: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, "writer", firstClaim), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the writer pod: %v", err)
	}
	waitForRunning(t, namespace, "writer")
	writeLegacyTree(t, namespace, "writer")
	checksumBefore := treeChecksum(t, namespace, "writer")

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, firstClaim, metav1.GetOptions{})
	if err != nil || pvc.Spec.VolumeName == "" {
		t.Fatalf("the first PVC is not bound: %v (volumeName %q)", err, pvc.Spec.VolumeName)
	}
	pvName := pvc.Spec.VolumeName
	firstUID := pvc.UID
	// Registered now, so a failure anywhere below still reclaims: the
	// namespace cleanup deletes PVCs but a Retain PV and its LocalVolume
	// would otherwise outlive this test as residue.
	t.Cleanup(func() { reclaimRetainedVolume(t, namespace, pvName) })

	patchPV(t, pvName, `{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}`)

	volume := localVolume(t, pvName)
	volumePath := volume.Spec.Path
	if volume.Status.Phase != v1alpha1.VolumePhaseReady || volume.Status.RetainedAt != nil {
		t.Fatalf("precondition: phase %q retainedAt %v, want Ready and nil", volume.Status.Phase, volume.Status.RetainedAt)
	}

	// --- 2. Delete pod and PVC: Released, Retained, data still there. --
	deletePodAndWait(t, namespace, "writer")
	deleteClaimAndWait(t, namespace, firstClaim)

	waitForPVPhase(t, pvName, corev1.VolumeReleased)
	waitForVolume(t, pvName, "phase Retained with formerClaim naming the first PVC",
		func(lv *v1alpha1.LocalVolume) (bool, string) {
			ok := lv.Status.Phase == v1alpha1.VolumePhaseRetained &&
				lv.Status.RetainedAt != nil &&
				lv.Status.FormerClaim != nil &&
				lv.Status.FormerClaim.Namespace == namespace &&
				lv.Status.FormerClaim.Name == firstClaim &&
				lv.Status.FormerClaim.UID == string(firstUID)
			return ok, fmt.Sprintf("phase=%s retainedAt=%v formerClaim=%+v", lv.Status.Phase, lv.Status.RetainedAt, lv.Status.FormerClaim)
		})
	if !mustDirOnNode(t, volumePath) || !mustFileOnNode(t, volumePath+"/tree/a.bin") {
		t.Fatalf("the retained volume's data is gone from %s on node %s", volumePath, e2eVM)
	}
	// The condition is health, the phase is state.
	if c := readyCondition(localVolume(t, pvName)); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Ready condition on a Retained volume = %+v, want True", c)
	}

	// --- 3. Rebind step one: clear claimRef -> Available -> Ready. -----
	patchPV(t, pvName, `{"spec":{"claimRef":null}}`)
	waitForPVPhase(t, pvName, corev1.VolumeAvailable)
	waitForVolume(t, pvName, "phase Ready with the mark cleared",
		func(lv *v1alpha1.LocalVolume) (bool, string) {
			return lv.Status.Phase == v1alpha1.VolumePhaseReady && lv.Status.RetainedAt == nil && lv.Status.FormerClaim == nil,
				fmt.Sprintf("phase=%s retainedAt=%v formerClaim=%+v", lv.Status.Phase, lv.Status.RetainedAt, lv.Status.FormerClaim)
		})

	// --- 4. Rebind step two: a new PVC naming the PV; Bound; data. -----
	// volumeName set, so the binder takes syncUnboundClaim's "user asked
	// for a specific PV" branch: checkVolumeSatisfyClaim, then bind, with
	// no WaitForFirstConsumer delay (read at v1.27.4).
	second := claim(namespace, secondClaim)
	second.Spec.VolumeName = pvName
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, second, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the second PVC: %v", err)
	}
	waitForPVPhase(t, pvName, corev1.VolumeBound)
	pvc2, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, secondClaim, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitForVolume(t, pvName, "spec.claim naming the second PVC",
		func(lv *v1alpha1.LocalVolume) (bool, string) {
			c := lv.Spec.Claim
			return c != nil && c.Namespace == namespace && c.Name == secondClaim && c.UID == string(pvc2.UID),
				fmt.Sprintf("spec.claim=%+v", c)
		})

	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, "reader", secondClaim), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the reader pod: %v", err)
	}
	waitForRunning(t, namespace, "reader")
	if checksumAfter := treeChecksum(t, namespace, "reader"); checksumAfter != checksumBefore {
		t.Fatalf("the tree read through the rebound claim differs: %s before, %s after", checksumBefore, checksumAfter)
	}

	// --- 5. Retain again, then reclaim by deleting the LocalVolume. ----
	deletePodAndWait(t, namespace, "reader")
	deleteClaimAndWait(t, namespace, secondClaim)
	waitForPVPhase(t, pvName, corev1.VolumeReleased)
	waitForVolume(t, pvName, "phase Retained with formerClaim naming the SECOND PVC",
		func(lv *v1alpha1.LocalVolume) (bool, string) {
			ok := lv.Status.Phase == v1alpha1.VolumePhaseRetained && lv.Status.FormerClaim != nil &&
				lv.Status.FormerClaim.Name == secondClaim && lv.Status.FormerClaim.UID == string(pvc2.UID)
			return ok, fmt.Sprintf("phase=%s formerClaim=%+v", lv.Status.Phase, lv.Status.FormerClaim)
		})

	if err := crClient.Delete(ctx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}); err != nil {
		t.Fatalf("deleting the LocalVolume (the destroy-this-data action): %v", err)
	}
	eventually(t, 3*time.Minute, "the LocalVolume to be gone (node-cleanup finalizer cleared)",
		func(ctx context.Context) (bool, string, error) {
			var lv v1alpha1.LocalVolume
			err := crClient.Get(ctx, client.ObjectKey{Name: pvName}, &lv)
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s finalizers=%v err=%v", lv.Status.Phase, lv.Finalizers, err), nil
		})
	if mustDirOnNode(t, volumePath) {
		t.Fatalf("the directory %s survived the LocalVolume's deletion on node %s", volumePath, e2eVM)
	}
	// The PV outlives the LocalVolume by design.
	pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the Released PV should still exist after the LocalVolume was reclaimed: %v", err)
	}
	if pv.Status.Phase != corev1.VolumeReleased {
		t.Fatalf("PV phase = %s after reclamation, want Released", pv.Status.Phase)
	}
	if err := clientset.CoreV1().PersistentVolumes().Delete(ctx, pvName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the PV: %v", err)
	}
	eventually(t, time.Minute, "the PV to be gone", func(ctx context.Context) (bool, string, error) {
		_, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
	})
}

func patchPV(t *testing.T, name, patch string) {
	t.Helper()
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(context.Background(), name,
		types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		t.Fatalf("patching PV %s with %s: %v", name, patch, err)
	}
}

func localVolume(t *testing.T, name string) *v1alpha1.LocalVolume {
	t.Helper()
	var lv v1alpha1.LocalVolume
	if err := crClient.Get(context.Background(), client.ObjectKey{Name: name}, &lv); err != nil {
		t.Fatalf("reading LocalVolume %s: %v", name, err)
	}
	return &lv
}

func readyCondition(lv *v1alpha1.LocalVolume) *metav1.Condition {
	for i := range lv.Status.Conditions {
		if lv.Status.Conditions[i].Type == "Ready" {
			return &lv.Status.Conditions[i]
		}
	}
	return nil
}

func waitForVolume(t *testing.T, name, what string, ok func(*v1alpha1.LocalVolume) (bool, string)) {
	t.Helper()
	eventually(t, 3*time.Minute, "LocalVolume "+name+" to reach "+what,
		func(ctx context.Context) (bool, string, error) {
			var lv v1alpha1.LocalVolume
			if err := crClient.Get(ctx, client.ObjectKey{Name: name}, &lv); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			done, observed := ok(&lv)
			return done, observed, nil
		})
}

func deletePodAndWait(t *testing.T, namespace, name string) {
	t.Helper()
	if err := clientset.CoreV1().Pods(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("deleting pod %s/%s: %v", namespace, name, err)
	}
	eventually(t, 3*time.Minute, "pod "+name+" to be gone", func(ctx context.Context) (bool, string, error) {
		_, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
	})
}

func deleteClaimAndWait(t *testing.T, namespace, name string) {
	t.Helper()
	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("deleting PVC %s/%s: %v", namespace, name, err)
	}
	eventually(t, 3*time.Minute, "PVC "+name+" to be gone", func(ctx context.Context) (bool, string, error) {
		_, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
	})
}

// reclaimRetainedVolume is the cleanup for a Retain PV. It runs BEFORE
// the namespace cleanup (t.Cleanup is LIFO and it is registered after
// newNamespace), so it must delete this namespace's pods and claims
// itself -- nothing else would reclaim the LocalVolume or the PV, and
// The delete guard refuses the LocalVolume delete while the PV is Bound
// or Available.
func reclaimRetainedVolume(t *testing.T, namespace, pvName string) {
	t.Helper()
	ctx := context.Background()
	if err := clientset.CoreV1().Pods(namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
		t.Logf("cleanup: deleting pods in %s: %v", namespace, err)
	}
	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
		t.Logf("cleanup: deleting claims in %s: %v", namespace, err)
	}
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && pv.Status.Phase == corev1.VolumeReleased) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err := crClient.Delete(ctx, &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}); err != nil && !apierrors.IsNotFound(err) {
		t.Logf("cleanup: deleting LocalVolume %s: %v", pvName, err)
	}
	for time.Now().Before(deadline) {
		var lv v1alpha1.LocalVolume
		if err := crClient.Get(ctx, client.ObjectKey{Name: pvName}, &lv); apierrors.IsNotFound(err) {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err := clientset.CoreV1().PersistentVolumes().Delete(ctx, pvName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Logf("cleanup: deleting PV %s: %v", pvName, err)
	}
}
