//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/test/e2e/nodeexec"
)

// legacyProvisionerDeployment is the workload whose removal the whole premise is
// about REMOVING. Named here rather than reused from
// installLegacyProvisioner's inline literal because this file deletes it
// on purpose, which is the opposite operation.
const legacyProvisionerDeployment = "local-path-provisioner"

// TestLegacyGCCollectsAfterUpstreamIsRemoved is the headline claim,
// end to end and against the real thing: local-path-provisioner can be
// REMOVED and its volumes still get cleaned up.
func TestLegacyGCCollectsAfterUpstreamIsRemoved(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-collected"
	const podName = "legacy-collected-writer"

	// --- 1. A real legacy volume, provisioned by upstream itself. -----
	//
	// Not a hand-written PV: what must be proven is that collection copes
	// with what upstream ACTUALLY emits -- spec.hostPath rather than
	// spec.local, a directory named <pv>_<ns>_<pvc>, and a nodeAffinity
	// on kubernetes.io/hostname.
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, legacyClaim(namespace, claimName, legacyStorageClass), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy PVC: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, podName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy workload: %v", err)
	}
	waitForRunning(t, namespace, podName)

	// Small on purpose: the pool is a 4 GiB sparse loopback image and
	// nothing here is a byte-accounting assertion. What the tree buys is
	// that the directory removed below is a NON-EMPTY one with a
	// subdirectory in it, so a teardown that only unlinks an empty
	// directory does not pass.
	if stdout, stderr, err := shInPod(t, namespace, podName, `set -e
mkdir -p /data/tree/sub
dd if=/dev/urandom of=/data/tree/a.bin bs=1k count=256
dd if=/dev/urandom of=/data/tree/sub/b.bin bs=1k count=256
sync`); err != nil {
		t.Fatalf("writing the legacy tree: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the bound legacy PVC: %v", err)
	}
	pvName := pvc.Spec.VolumeName
	if pvName == "" {
		t.Fatalf("the legacy PVC is not bound; upstream provisioned nothing")
	}
	pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the legacy PV: %v", err)
	}
	describeLegacyPV(t, "while bound, with upstream still running", pv)

	// The path is read VERBATIM from the PV and never reconstructed:
	// upstream's directory is <pv>_<ns>_<pvc> by default and its
	// pathPattern is configurable besides, so a reconstructed path names
	// a directory that does not exist -- and the assertion below is about
	// the one that does.
	if pv.Spec.HostPath == nil {
		t.Fatalf("PV %s carries no spec.hostPath; upstream v0.0.31 was measured to emit one "+
			"(spec.local = %v), and this test reads the directory to delete out of it",
			pvName, pv.Spec.Local)
	}
	legacyDir := pv.Spec.HostPath.Path

	// The measured shape, checked but NOT fatal. It is open what
	// upstream actually emits; a shape that has drifted is a FINDING and
	// this test should still go on to measure the removal, using the
	// verbatim path above rather than this expectation.
	if want := fmt.Sprintf("%s/%s_%s_%s", e2ePoolPath, pvName, namespace, claimName); legacyDir != want {
		t.Errorf("upstream's directory is %q, and the measured shape is <pv>_<ns>_<pvc> (%q). "+
			"That is a finding about upstream rather than about this driver -- collection below "+
			"uses the PV's own path verbatim and is unaffected", legacyDir, want)
	}

	// A SECOND directory in the same pool, untouched by anything below.
	// The containment is about what ELSE a recursive delete could
	// reach, and no assertion about the collected volume can see that.
	neighbour := createUntouchedNeighbour(t, namespace)

	// --- 2. Opt in,. ------------------------------------
	//
	// Registered BEFORE the assertions, so an early t.Fatalf still
	// restores the shared pool. ONE pool serves this whole package
	// (test/e2e/values.yaml defines a single one), and Go runs tests
	// within a file in source order -- leaving it at Delete would opt the
	// negative control below silently in, where it would then pass or
	// fail for a reason that has nothing to do with what it claims.
	patchPoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCDelete)
	t.Cleanup(func() { restorePoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCRetain) })

	// A stranded volume this test fails to collect is stranded for good:
	// upstream is removed in step 4 and the cleanup above puts the pool
	// back to Retain, so nothing left in the cluster would ever reclaim
	// it. On the passing path both of these are already gone and this is
	// a no-op; on a failing one it keeps the next run's pool clean.
	t.Cleanup(func() { releaseStrandedLegacyVolume(t, pvName, legacyDir) })

	// --- 3. Confirm the directory is really there before we claim it
	// went away. An assertion that something is absent proves
	// nothing unless it was present first. --------------------
	if !mustDirOnNode(t, legacyDir) {
		t.Fatalf("the legacy directory %s does not exist on node %s before anything deleted it, "+
			"so the removal assertion below could not fail", legacyDir, e2eVM)
	}
	if !mustDirOnNode(t, neighbour) {
		t.Fatalf("the untouched neighbour %s does not exist on node %s, so the blast-radius "+
			"assertion below could not fail", neighbour, e2eVM)
	}

	// --- 4. REMOVE UPSTREAM. This is the step the whole subsystem is
	// for, and it must happen BEFORE the PVC is deleted -- with
	// upstream still running, its own deleter would do the work
	// and this test would pass without our controller doing
	// anything at all. ------------------------------------------
	removeUpstreamProvisioner(t)

	// --- 5. Delete the workload, then the PVC. ------------------------
	//
	// The pod goes first: kubernetes.io/pvc-protection holds the claim
	// alive while a pod references it, so deleting the PVC first simply
	// hangs.
	deleteLegacyWorkloadAndClaim(t, namespace, podName, claimName)

	// --- 6. The PV strands in Released, as measured -- or is gone
	// already, because our own collector beat this wait. --------
	//
	// "Released OR absent", not Released alone, and the disjunct is a
	// RACE THIS TEST ITSELF ARMED. Step 2 opted the pool into collection
	// before step 5 deleted the claim, so from the instant the PV goes
	// Released our controller is entitled to collect it -- and step 7 is
	// this test waiting for exactly that. On a fast pass the PV can go
	// Released and be deleted between two polls of this loop, and
	// insisting on catching the intermediate phase turns step 7's own
	// success into a three-minute timeout. Measured: it flaked once in
	// The full run.
	//
	// legacygc.AnnotationCollectingAt is documentation here, not a third
	// success condition: legacygc.Ours requires phase Released, so a PV
	// this driver marked or collected was Released first by construction
	// and "absent" already implies it.
	stranded := waitForReleasedOrAbsentPV(t, pvName)
	if stranded != nil {
		describeLegacyPV(t, "after upstream was deleted and the PVC removed", stranded)
	} else {
		t.Logf("legacy PV %s: ABSENT when this wait observed it -- collection won the "+
			"race, which is step 7's outcome reached early rather than a failure", pvName)
	}

	// The two properties GC's selection rests on, asserted rather than
	// assumed, because the whole point is that nobody had measured
	// them on an upstream PV whose provisioner was removed mid-life. If
	// either has drifted, Ours() returns false and the waits below time
	// out saying nothing about the cause.
	if got := pv.Annotations["pv.kubernetes.io/provisioned-by"]; got != "rancher.io/local-path" {
		t.Fatalf("the legacy PV's pv.kubernetes.io/provisioned-by is %q, want %q. That "+
			"annotation is not merely a filter: it was measured to be what makes "+
			"kube-controller-manager stand down, and legacygc.Ours keys on it. Without it "+
			"this population is not GC's to collect at all", got, "rancher.io/local-path")
	}
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Fatalf("the legacy PV's reclaimPolicy is %q, want %q; legacygc.Ours refuses Retain "+
			"deliberately, because that is the one case where an operator has said keep this data",
			pv.Spec.PersistentVolumeReclaimPolicy, corev1.PersistentVolumeReclaimDelete)
	}

	// --- 7. Our controller collects it. -------------------------------
	eventually(t, 4*time.Minute, "the legacy directory to be removed from the pool",
		func(ctx context.Context) (bool, string, error) {
			present, err := dirOnNode(legacyDir)
			if err != nil {
				return false, "", err
			}
			if !present {
				return true, "", nil
			}
			return false, fmt.Sprintf("%s is still on node %s", legacyDir, e2eVM), nil
		})

	// Sized for TWO stacked reconciles, not one. The directory going away
	// is the node agent finishing with the cleanup record; the PV is
	// deleted on the GC pass that sees the record's releasedAt, normally
	// triggered by the LocalVolume watch within seconds.
	eventually(t, 3*time.Minute, "the stranded PersistentVolume to be deleted",
		func(ctx context.Context) (bool, string, error) {
			observed, err := clientset.CoreV1().PersistentVolumes().
				Get(ctx, pvName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("getting the PV: %v", err), nil
			}
			return false, fmt.Sprintf("phase=%s deletionTimestamp=%v finalizers=%v",
				observed.Status.Phase, observed.DeletionTimestamp, observed.Finalizers), nil
		})

	// The cleanup record is transient by design: the
	// controller creates it, deletes it, and the node agent's finalizer
	// is what makes that deletion do the work. One left behind means the
	// release never completed, which the directory assertion above
	// cannot distinguish from a slow one that eventually did.
	var leftover v1alpha1.LocalVolume
	switch err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &leftover); {
	case apierrors.IsNotFound(err):
	case err != nil:
		t.Errorf("checking that no cleanup record survived: %v", err)
	default:
		t.Errorf("LocalVolume %s still exists after collection (phase=%s finalizers=%v "+
			"legacyCleanup=%t); the cleanup record is meant to be created and deleted within "+
			"the collection, and one left behind holds a project ID for a volume that no "+
			"longer exists", leftover.Name, leftover.Status.Phase, leftover.GetFinalizers(),
			leftover.Spec.LegacyCleanup)
	}

	// --- 8. And nothing else in the pool went with it. ----------------
	//
	// A recursive delete that took the pool root or a sibling volume with
	// it would satisfy every assertion above.
	if !mustDirOnNode(t, e2ePoolPath) {
		t.Fatalf("THE POOL ROOT %s IS GONE from node %s. Collection removed the containing pool "+
			"rather than the volume directory inside it", e2ePoolPath, e2eVM)
	}
	if !mustDirOnNode(t, neighbour) {
		t.Errorf("the untouched neighbour %s is gone from node %s. Nothing in this test asked "+
			"for it to be collected: it has no PersistentVolume, no claim and no LocalVolume, "+
			"and it exists only to catch a delete whose blast radius reached past the one "+
			"directory named by the PV", neighbour, e2eVM)
	}
	if !mustFileOnNode(t, neighbour+"/sub/keepme") {
		t.Errorf("the untouched neighbour %s survives but its contents do not; a delete that "+
			"emptied a sibling directory rather than removing it is the same data loss with a "+
			"tidier `ls`", neighbour)
	}
}

// TestLegacyGCLeavesAPVAloneUnderTheDefaultPolicy is the opt-in guarantee, and a
// non-degradation assertion of the kind that goes inert unnoticed. It was proven
// able to fail by inverting the policy gate and re-running against a real cluster.
func TestLegacyGCLeavesAPVAloneUnderTheDefaultPolicy(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-retained"
	const podName = "legacy-retained-writer"

	// The pool is at Retain in test/e2e/values.yaml, so a fresh
	// e2e-deploy already starts opted out -- but this asserts it rather
	// than inheriting it. The contract is that one named scenario can
	// be re-run with -run against an already-deployed VM, and a pool left
	// at Delete by an interrupted run would otherwise make this test fail
	// as though the product were broken.
	patchPoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCRetain)
	t.Cleanup(func() { restorePoolPolicy(t, e2ePoolName, v1alpha1.LegacyGCRetain) })

	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, legacyClaim(namespace, claimName, legacyStorageClass), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy PVC: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, podName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy workload: %v", err)
	}
	waitForRunning(t, namespace, podName)
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"dd if=/dev/urandom of=/data/keep.bin bs=1k count=256 && sync"); err != nil {
		t.Fatalf("writing the legacy data: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the bound legacy PVC: %v", err)
	}
	pvName := pvc.Spec.VolumeName
	if pvName == "" {
		t.Fatalf("the legacy PVC is not bound; upstream provisioned nothing")
	}
	pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the legacy PV: %v", err)
	}
	if pv.Spec.HostPath == nil {
		t.Fatalf("PV %s carries no spec.hostPath (spec.local = %v)", pvName, pv.Spec.Local)
	}
	legacyDir := pv.Spec.HostPath.Path

	// Deliberately stranded by this test, and with upstream removed
	// nothing else in the cluster will ever reclaim it -- reclamation is
	// exactly what this test proves does NOT happen under Retain. So the
	// test that stranded it owns removing it, or every run of this suite
	// leaves a Released PersistentVolume and its directory behind.
	t.Cleanup(func() { releaseStrandedLegacyVolume(t, pvName, legacyDir) })

	if !mustDirOnNode(t, legacyDir) {
		t.Fatalf("the legacy directory %s does not exist on node %s to begin with", legacyDir, e2eVM)
	}

	removeUpstreamProvisioner(t)
	deleteLegacyWorkloadAndClaim(t, namespace, podName, claimName)
	waitForPVPhase(t, pvName, corev1.VolumeReleased)

	// 90 seconds, and the number is load-bearing: it must exceed
	// legacygc.DefaultResyncPeriod (60s) so that GC has demonstrably had
	// a full pass in which it could have acted, rather than merely not
	// having got round to it yet.
	consistently(t, 90*time.Second, "the PersistentVolume and its directory to survive",
		func(ctx context.Context) (bool, string, error) {
			observed, err := clientset.CoreV1().PersistentVolumes().
				Get(ctx, pvName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, fmt.Sprintf("PersistentVolume %s was DELETED under legacyGCPolicy "+
					"Retain; collection is opt-in and this pool has not opted in",
					pvName), nil
			}
			if err != nil {
				return false, "", err
			}
			if observed.DeletionTimestamp != nil {
				return false, fmt.Sprintf("PersistentVolume %s is being deleted "+
					"(deletionTimestamp=%v) under legacyGCPolicy Retain",
					pvName, observed.DeletionTimestamp), nil
			}
			// THE assertion of the pair. A PV left alone with its data
			// already removed is the same silent loss, and only this half
			// can see it.
			present, err := dirOnNode(legacyDir)
			if err != nil {
				return false, "", err
			}
			if !present {
				return false, fmt.Sprintf("the directory %s was REMOVED from node %s under "+
					"legacyGCPolicy Retain, even though PersistentVolume %s survives",
					legacyDir, e2eVM, pvName), nil
			}
			return true, "", nil
		})
}

// --- helpers -------------------------------------------------------

// patchPoolPolicy sets a pool's legacyGCPolicy and READS IT BACK.
func patchPoolPolicy(t *testing.T, name string, policy v1alpha1.LegacyGCPolicy) {
	t.Helper()
	if err := setPoolPolicy(name, policy); err != nil {
		t.Fatalf("setting legacyGCPolicy on pool %s: %v", name, err)
	}
}

// restorePoolPolicy is patchPoolPolicy for t.Cleanup, and it reports with
// t.Errorf rather than t.Fatalf for adoption_test.go's pollUntil reason:
// a Fatalf inside a cleanup runtime.Goexit()s out of the cleanup loop, so
// every cleanup registered earlier -- removing the upstream provisioner
// among them -- silently never runs.
func restorePoolPolicy(t *testing.T, name string, policy v1alpha1.LegacyGCPolicy) {
	t.Helper()
	if err := setPoolPolicy(name, policy); err != nil {
		t.Errorf("restoring legacyGCPolicy %s on the SHARED pool %s: %v. Every test in this "+
			"package uses this one pool; left at the wrong value it changes what the next "+
			"test sees", policy, name, err)
	}
}

func setPoolPolicy(name string, policy v1alpha1.LegacyGCPolicy) error {
	ctx := context.Background()
	patch := fmt.Sprintf(`{"spec":{"legacyGCPolicy":%q}}`, policy)
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := crClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("patching: %w", err)
	}
	var observed v1alpha1.LocalVolumePool
	if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &observed); err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	if observed.Spec.LegacyGCPolicy != policy {
		return fmt.Errorf("the patch did not stick: legacyGCPolicy is %q, want %q",
			observed.Spec.LegacyGCPolicy, policy)
	}
	return nil
}

// removeUpstreamProvisioner deletes local-path-provisioner's Deployment
// and waits for its pods to be gone.
func removeUpstreamProvisioner(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	policy := metav1.DeletePropagationForeground
	if err := clientset.AppsV1().Deployments(legacyNamespace).Delete(ctx,
		legacyProvisionerDeployment, metav1.DeleteOptions{PropagationPolicy: &policy},
	); err != nil {
		t.Fatalf("deleting upstream's Deployment %s/%s: %v",
			legacyNamespace, legacyProvisionerDeployment, err)
	}

	eventually(t, 3*time.Minute, "upstream's provisioner pods to be gone",
		func(ctx context.Context) (bool, string, error) {
			pods, err := clientset.CoreV1().Pods(legacyNamespace).List(ctx, metav1.ListOptions{
				LabelSelector: "app=" + legacyProvisionerDeployment,
			})
			if err != nil {
				return false, fmt.Sprintf("listing them: %v", err), nil
			}
			if len(pods.Items) == 0 {
				return true, "", nil
			}
			var states []string
			for i := range pods.Items {
				states = append(states, fmt.Sprintf("%s=%s (deletionTimestamp=%v)",
					pods.Items[i].Name, pods.Items[i].Status.Phase, pods.Items[i].DeletionTimestamp))
			}
			return false, strings.Join(states, " "), nil
		})
}

// deleteLegacyWorkloadAndClaim removes the pod and then the claim, and
// waits for both. The order is kubernetes.io/pvc-protection's: a claim
// still referenced by a pod is held, so deleting it first hangs.
func deleteLegacyWorkloadAndClaim(t *testing.T, namespace, podName, claimName string) {
	t.Helper()
	ctx := context.Background()

	if err := clientset.CoreV1().Pods(namespace).
		Delete(ctx, podName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the legacy workload: %v", err)
	}
	eventually(t, 3*time.Minute, fmt.Sprintf("pod %s/%s to be gone", namespace, podName),
		func(ctx context.Context) (bool, string, error) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err), nil
			}
			return false, "phase=" + string(pod.Status.Phase), nil
		})

	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Delete(ctx, claimName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the legacy PVC: %v", err)
	}
	eventually(t, 3*time.Minute, fmt.Sprintf("PVC %s/%s to be gone", namespace, claimName),
		func(ctx context.Context) (bool, string, error) {
			claim, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
				Get(ctx, claimName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err), nil
			}
			return false, fmt.Sprintf("phase=%s finalizers=%v",
				claim.Status.Phase, claim.GetFinalizers()), nil
		})
}

// waitForPVPhase waits for a PersistentVolume to reach one phase and
// returns it as observed there.
func waitForPVPhase(t *testing.T, pvName string, phase corev1.PersistentVolumePhase) *corev1.PersistentVolume {
	t.Helper()

	var observed *corev1.PersistentVolume
	eventually(t, 3*time.Minute, fmt.Sprintf("PersistentVolume %s to be %s", pvName, phase),
		func(ctx context.Context) (bool, string, error) {
			pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err), nil
			}
			if pv.Status.Phase == phase {
				observed = pv
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s reason=%q message=%q",
				pv.Status.Phase, pv.Status.Reason, pv.Status.Message), nil
		})
	return observed
}

// waitForReleasedOrAbsentPV waits for a PersistentVolume to reach
// Released OR to be gone, and returns the observed object -- NIL when it
// was already absent.
func waitForReleasedOrAbsentPV(t *testing.T, pvName string) *corev1.PersistentVolume {
	t.Helper()

	var observed *corev1.PersistentVolume
	eventually(t, 3*time.Minute, fmt.Sprintf("PersistentVolume %s to be Released or absent", pvName),
		func(ctx context.Context) (bool, string, error) {
			pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, "", nil
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err), nil
			}
			if pv.Status.Phase == corev1.VolumeReleased {
				observed = pv
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s reason=%q message=%q",
				pv.Status.Phase, pv.Status.Reason, pv.Status.Message), nil
		})
	return observed
}

// describeLegacyPV logs what has to be settled about one
// upstream-provisioned PersistentVolume at one moment in its life.
func describeLegacyPV(t *testing.T, when string, pv *corev1.PersistentVolume) {
	t.Helper()

	keys := make([]string, 0, len(pv.Annotations))
	for key := range pv.Annotations {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	annotations := make([]string, 0, len(keys))
	for _, key := range keys {
		annotations = append(annotations, fmt.Sprintf("%s=%q", key, pv.Annotations[key]))
	}

	source := "(neither hostPath nor local)"
	switch {
	case pv.Spec.HostPath != nil:
		hostPathType := "(unset)"
		if pv.Spec.HostPath.Type != nil {
			hostPathType = string(*pv.Spec.HostPath.Type)
		}
		source = fmt.Sprintf("hostPath{path=%s, type=%s}", pv.Spec.HostPath.Path, hostPathType)
	case pv.Spec.Local != nil:
		source = fmt.Sprintf("local{path=%s}", pv.Spec.Local.Path)
	}

	var affinity []string
	if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
			for _, expression := range term.MatchExpressions {
				affinity = append(affinity, fmt.Sprintf("%s %s %v",
					expression.Key, expression.Operator, expression.Values))
			}
		}
	}

	t.Logf("upstream measurement (%s): PersistentVolume %s\n"+
		"  phase=%s reclaimPolicy=%s storageClass=%s capacity=%v\n"+
		"  source=%s\n"+
		"  nodeAffinity=[%s]\n"+
		"  claimRef=%v deletionTimestamp=%v finalizers=%v\n"+
		"  annotations=[%s]",
		when, pv.Name,
		pv.Status.Phase, pv.Spec.PersistentVolumeReclaimPolicy, pv.Spec.StorageClassName,
		pv.Spec.Capacity, source, strings.Join(affinity, "; "),
		claimRefSummary(pv), pv.DeletionTimestamp, pv.Finalizers,
		strings.Join(annotations, " "))
}

func claimRefSummary(pv *corev1.PersistentVolume) string {
	if pv.Spec.ClaimRef == nil {
		return "(none)"
	}
	return pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
}

// createUntouchedNeighbour makes a second, upstream-shaped directory
// inside the pool and registers its removal.
func createUntouchedNeighbour(t *testing.T, namespace string) string {
	t.Helper()

	// Upstream's <pv>_<ns>_<pvc> shape, so nothing distinguishes it from
	// a real legacy directory at the layer this is a test of. The
	// namespace is generated per run, so repeated runs do not collide.
	dir := fmt.Sprintf("%s/pvc-untouched-neighbour_%s_sibling", e2ePoolPath, namespace)

	if _, err := runOnNode(fmt.Sprintf(
		"mkdir -p %s/sub && dd if=/dev/zero of=%s/sub/keepme bs=1k count=64 status=none && sync",
		shellQuote(dir), shellQuote(dir))); err != nil {
		t.Fatalf("creating the untouched neighbour on node %s: %v", e2eVM, err)
	}
	t.Cleanup(func() { removeTreeOnNode(t, dir) })
	return dir
}

// releaseStrandedLegacyVolume removes a legacy volume that nothing in the
// cluster will ever reclaim, and is written for t.Cleanup: it reports
// with t.Errorf and tolerates everything already being gone.
func releaseStrandedLegacyVolume(t *testing.T, pvName, dir string) {
	t.Helper()
	ctx := context.Background()

	err := clientset.CoreV1().PersistentVolumes().Delete(ctx, pvName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting stranded PersistentVolume %s: %v", pvName, err)
	}
	if err == nil {
		pollUntil(t, 2*time.Minute, fmt.Sprintf("stranded PersistentVolume %s to be gone", pvName),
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
	removeTreeOnNode(t, dir)
}

// --- the node ----------------------------------------------------------
//
// framework_test.go's package comment names xfsQuotaReportOnNode as the
// one exception to "every assertion here is something a cluster client
// can see". These are the second, and they are here for the same reason
// it is: the deliverable is that a DIRECTORY stops existing, and no
// Kubernetes object reports that. Every cluster-visible assertion in this
// file -- the PV deleted, the cleanup record gone, the events -- would
// still pass on a collection that removed the objects and left the data
// on disk, which is exactly the failure that makes a pool fill for
// reasons nothing accounts for.
//
// test/e2e/nodeexec decides how these commands reach the node: `limactl`
// locally, plain `sudo` in CI. Locally, `limactl` is already a build
// dependency of every VM-lifecycle Makefile target, so this asks nothing
// new of the developer's machine.

// runOnNode runs a shell script as root on the node hosting the pool and
// returns its stdout.
//
// Where "the node" is depends on E2E_NODE_EXEC: a Lima VM locally, the
// runner itself in CI. test/e2e/nodeexec owns that choice; this function
// owns running what it returns and reporting what failed.
func runOnNode(script string) (string, error) {
	argv, err := nodeexec.CommandHere(nodeExecMode, e2eVM, script)
	if err != nil {
		// Unreachable in practice -- TestMain validated the same three
		// inputs at startup -- but returned rather than ignored, because
		// "unreachable" is a claim about code that has since moved.
		return "", err
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("`%s`: %w\nstderr: %s",
			strings.Join(argv, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// dirOnNode reports whether path is a directory in the VM.
func dirOnNode(path string) (bool, error) {
	return probeOnNode(path, "-d")
}

// fileOnNode is dirOnNode for a regular file.
func fileOnNode(path string) (bool, error) {
	return probeOnNode(path, "-f")
}

func probeOnNode(path, test string) (bool, error) {
	out, err := runOnNode(fmt.Sprintf("if [ %s %s ]; then echo PRESENT; else echo ABSENT; fi",
		test, shellQuote(path)))
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(out) {
	case "PRESENT":
		return true, nil
	case "ABSENT":
		return false, nil
	default:
		return false, fmt.Errorf("probing %s on node %s returned neither PRESENT nor ABSENT: %q",
			path, e2eVM, out)
	}
}

func mustDirOnNode(t *testing.T, path string) bool {
	t.Helper()
	present, err := dirOnNode(path)
	if err != nil {
		t.Fatalf("checking whether %s exists on node %s: %v", path, e2eVM, err)
	}
	return present
}

func mustFileOnNode(t *testing.T, path string) bool {
	t.Helper()
	present, err := fileOnNode(path)
	if err != nil {
		t.Fatalf("checking whether the file %s exists on node %s: %v", path, e2eVM, err)
	}
	return present
}

// removeTreeOnNode deletes a directory tree in the VM, refusing anything
// that is not strictly inside the pool.
func removeTreeOnNode(t *testing.T, path string) {
	t.Helper()

	clean := strings.TrimRight(path, "/")
	switch {
	case !strings.HasPrefix(clean, e2ePoolPath+"/"):
		t.Errorf("refusing to remove %q on node %s: it is not inside the pool %s",
			path, e2eVM, e2ePoolPath)
		return
	case strings.Contains(clean, ".."), strings.Contains(clean, "'"):
		t.Errorf("refusing to remove %q on node %s: the path is not a plain path under %s",
			path, e2eVM, e2ePoolPath)
		return
	}
	if _, err := runOnNode("rm -rf " + shellQuote(clean)); err != nil {
		t.Errorf("removing %s on node %s: %v", clean, e2eVM, err)
	}
}

// shellQuote wraps a path for `sh -c`. Every path this file passes is
// built from Kubernetes object names and the pool path, none of which can
// contain a single quote -- but the quoting is here rather than argued
// away, because the argument would have to be re-made by every future
// caller.
func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
