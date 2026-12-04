//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const mebibyte = 1 << 20

const (
	// legacyNamespace is where upstream's own manifest puts itself, kept
	// unchanged so the fixture stays diffable against the release
	// artefact it was copied from.
	legacyNamespace = "local-path-storage"

	// legacyStorageClass is the class whose nodePathMap the fixture
	// repoints at the XFS pool. Upstream calls it `local-path`; ours has
	// that name (this driver reuses it deliberately), so the fixture renames it
	// and this constant is the renamed one.
	legacyStorageClass = "local-path-legacy"

	// legacyRootFSStorageClass is the class left on upstream's DEFAULT
	// path, and it is the one a stock install produces.
	legacyRootFSStorageClass = "local-path-legacy-rootfs"

	// legacyConfigMapName is the ConfigMap the provisioner reads its
	// config.json, setup, teardown and helperPod.yaml out of. Named
	// because assertFixtureImages checks the helper pod's image on that
	// one ConfigMap rather than on every ConfigMap in the fixture.
	legacyConfigMapName = "local-path-config"

	// legacyRootFSPath is that default. On this VM it resolves to the node's root
	// ext4 filesystem, which has no project quotas and therefore no pool.
	legacyRootFSPath = "/opt/local-path-provisioner"

	// annotationAdopt and annotationAdoptedAt are spelled out as
	// LITERALS rather than imported from internal/policy/adoption, and that
	// is the point. They are the strings an operator types into `kubectl
	// annotate` and the strings the migration runbook documents, so
	// they are API.
	annotationAdopt     = "localvolume.k8s.maxf.dev/adopt"
	annotationAdoptedAt = "localvolume.k8s.maxf.dev/adopted-at"

	// refusalPathOutsideEveryPool is the event Reason the containment refusal
	// carries, and a literal for the same reason as the annotations
	// above: it is what an operator greps `kubectl describe pv` for.
	refusalPathOutsideEveryPool = "PathOutsideEveryPool"
)

// legacyProvisionerFixture is upstream rancher/local-path-provisioner
// v0.0.31's deploy/local-path-storage.yaml with four deviations, each
// annotated in the file itself.
//
//go:embed testdata/local-path-provisioner.yaml
var legacyProvisionerFixture []byte

// TestAdoptALegacyVolumeWithoutRestartingItsWorkload is the migration scenario's
// adopt half. It is mandatory rather than optional because migration's failure
// mode is silent data loss, and this
// is the only layer that runs it against a real kubelet, a real upstream
// provisioner and a real XFS mount.
func TestAdoptALegacyVolumeWithoutRestartingItsWorkload(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-onxfs"
	const podName = "legacy-writer"

	// --- 1. A legacy volume, provisioned by upstream itself. ---------
	//
	// Not a hand-written PV. What has to be proven is that
	// adoption copes with what upstream ACTUALLY emits -- spec.hostPath
	// rather than spec.local, a directory named <pv>_<ns>_<pvc> rather
	// than after the PV, and a nodeAffinity on kubernetes.io/hostname.
	// A fixture PV would encode our belief about that shape and then
	// confirm it.
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, legacyClaim(namespace, claimName, legacyStorageClass), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy PVC: %v", err)
	}
	// Registered before the pod exists, so a failure anywhere below still
	// runs it. It is also registered AFTER newNamespace's cleanup, which
	// means it runs BEFORE it -- t.Cleanup is LIFO, and the ordering is
	// load-bearing: see releaseLegacyVolume.
	t.Cleanup(func() { releaseLegacyVolume(t, namespace, podName, claimName) })

	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, podName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy workload: %v", err)
	}
	waitForRunning(t, namespace, podName)

	// --- 2. Known data, including a symlink and a FIFO. --------------
	//
	// The symlink and the FIFO are NOT decoration. `xfs_quota`'s own
	// `project -s` skips both, and so does internal/linux/quota's walk --
	// so this is external confirmation that our skip policy matches the reference
	// implementation. A tree without
	// them never exercises that path at all.
	writeLegacyTree(t, namespace, podName)

	// --- 3. What must not change across adoption. --------------------
	before, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the workload before adoption: %v", err)
	}
	restartsBefore := restartCount(before)
	// The UID as well as the counter. restartCount alone cannot tell
	// "never restarted" from "this is a different pod": a recreated pod
	// starts again at 0, which compares equal.
	uidBefore := before.UID

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the bound legacy PVC: %v", err)
	}
	if pvc.Spec.VolumeName == "" {
		t.Fatalf("the legacy PVC is not bound; upstream provisioned nothing")
	}
	pvName := pvc.Spec.VolumeName

	pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the legacy PV: %v", err)
	}
	// Measured, and the rest of this test rests on it: v0.0.31 emits
	// spec.hostPath with type DirectoryOrCreate, not spec.local. Both are
	// adoptable, so this is not a requirement -- it is a
	// tripwire, because the path assertion below reads hostPath and
	// would silently compare against "" if upstream ever switched.
	if pv.Spec.HostPath == nil {
		t.Fatalf("PV %s carries no spec.hostPath; upstream v0.0.31 was measured to emit one "+
			"(spec.local = %v). The path assertions below read hostPath.", pvName, pv.Spec.Local)
	}
	hostPath := pv.Spec.HostPath.Path

	// The <pv>_<ns>_<pvc> shape, stated in full rather than derived from
	// what we read back. This is what makes the spec.path assertion in
	// step 6 a real test of the copy-verbatim rule: the shape below is NOT
	// e2ePoolPath + "/" + pvName, so an implementation that reconstructed
	// the path from the pool root and the CR name fails there rather than
	// passing tautologically.
	wantPath := fmt.Sprintf("%s/%s_%s_%s", e2ePoolPath, pvName, namespace, claimName)
	if hostPath != wantPath {
		t.Fatalf("legacy PV hostPath = %q, want %q (<pvName>_<namespace>_<pvcName> under the pool root)", hostPath, wantPath)
	}

	// --- 4. Ask for adoption. ----------------------------------------
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, annotationAdopt)
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("annotating PV %s for adoption: %v", pvName, err)
	}

	// --- 5. A LocalVolume NAMED AFTER THE PV reaches Ready. ----------
	//
	// The shared name is not cosmetic: the delete guard
	// finds the PV by the CR's name and reads NotFound as "allow", so a
	// CR named anything else turns the destroy-this-data guard into a
	// no-op for exactly the volumes carrying migrated production data.
	//
	// Ready rather than merely present, because Ready is what says the
	// stamping walk finished. A volume stuck in Stamping publishes
	// partial usage by design, and asserting usedBytes against it
	// would be racing the walk.
	var volume v1alpha1.LocalVolume
	eventually(t, 3*time.Minute, fmt.Sprintf("LocalVolume/%s to be Ready after adoption", pvName),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &volume); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if volume.Status.Phase == v1alpha1.VolumePhaseReady {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s projectID=%d usedBytes=%d visitedInodes=%d stampCursor=%q",
				volume.Status.Phase, volume.Status.ProjectID,
				volume.Status.UsedBytes, volume.Status.VisitedInodes, volume.Status.StampCursor), nil
		})

	// --- 6. Everything adoption promises, with the pod still running. ---
	if volume.Spec.Provenance != v1alpha1.ProvenanceAdopted {
		t.Errorf("spec.provenance = %q, want %q", volume.Spec.Provenance, v1alpha1.ProvenanceAdopted)
	}
	// And the reason it is not the pool's defaultQuotaMode: a
	// PVC that requested 1Gi and holds 50Gi would get bhard = 1Gi on its
	// first reconcile, which is immediate ENOSPC on live production data.
	if volume.Spec.QuotaMode != v1alpha1.QuotaModeAccount {
		t.Errorf("spec.quotaMode = %q, want %q; an adopted volume must not start enforcing",
			volume.Spec.QuotaMode, v1alpha1.QuotaModeAccount)
	}
	// Verbatim, character for character.
	if volume.Spec.Path != hostPath {
		t.Errorf("spec.path = %q, want the PV's hostPath %q verbatim; a path reconstructed from "+
			"the pool root and the CR name points at a directory that does not exist, which the "+
			"node agent then CREATES, stamps empty, and reports as 0 bytes used while the real "+
			"data sits unaccounted beside it", volume.Spec.Path, hostPath)
	}
	// Account mode holds no kernel limits at all. If either of these is
	// non-zero the kernel IS enforcing something on migrated data.
	if volume.Status.AppliedQuotaBytes != 0 {
		t.Errorf("status.appliedQuotaBytes = %d, want 0; Account mode must leave bhard unset",
			volume.Status.AppliedQuotaBytes)
	}
	if volume.Status.AppliedInodeLimit != 0 {
		t.Errorf("status.appliedInodeLimit = %d, want 0; Account mode must leave "+
			"d_ino_hardlimit unset", volume.Status.AppliedInodeLimit)
	}
	// The RATING is published anyway. The transition check and the
	// exceeds-request work list both compare against it rather than
	// against the applied limit, so an adopted volume with no rating is
	// invisible to the machinery that exists for adopted volumes.
	if volume.Status.InodeLimit <= 0 {
		t.Errorf("status.inodeLimit = %d, want > 0; the rating is published whether or not it "+
			"is enforced", volume.Status.InodeLimit)
	}

	// THE assertion. See this function's doc comment.
	const treeBytes = 10 * mebibyte
	// Logged, not only asserted. This layer is the slowest to debug, and
	// "how much margin does the >= have" is otherwise a question that can
	// only be answered by re-running the whole suite.
	t.Logf("the adopted volume accounts %d bytes over %d inodes (projectID=%d, "+
		"visitedInodes=%d); the fixture writes %d bytes of regular files",
		volume.Status.UsedBytes, volume.Status.InodesUsed, volume.Status.ProjectID,
		volume.Status.VisitedInodes, treeBytes)
	if volume.Status.UsedBytes < treeBytes {
		t.Errorf("status.usedBytes = %d, want >= %d for the ~10MiB tree this fixture writes. "+
			"At zero, this is exactly what a stamp WITHOUT the walk produces: "+
			"FS_IOC_FSSETXATTR's PROJINHERIT accounts only entries created after it. Short of "+
			"the total but above it, the walk ran and MISSED PART OF THE TREE -- tree/sub/c.bin "+
			"is 2MiB of it -- which understates every volume the transition check is about to "+
			"read (visitedInodes=%d, stampCursor=%q, projectID=%d)",
			volume.Status.UsedBytes, treeBytes, volume.Status.VisitedInodes,
			volume.Status.StampCursor, volume.Status.ProjectID)
	}
	// Cleared on completion rather than kept: it holds a filename out of
	// the tenant's own data and LocalVolume is cluster-scoped.
	if volume.Status.StampCursor != "" {
		t.Errorf("status.stampCursor = %q, want \"\" once the walk completes", volume.Status.StampCursor)
	}

	// The PV is marked, which is what stops the reconciler acting twice.
	adopted, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading PV %s after adoption: %v", pvName, err)
	}
	if _, ok := adopted.Annotations[annotationAdoptedAt]; !ok {
		t.Errorf("PV %s carries no %s annotation; without it the reconciler will adopt this "+
			"volume again on its next pass", pvName, annotationAdoptedAt)
	}

	// The data. `md5sum -c` inside the pod, over the manifest written
	// before the annotation existed.
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"cd /data && md5sum -c manifest.md5"); err != nil {
		t.Errorf("md5sum -c FAILED inside the still-running pod after adoption -- this is the "+
			"silent data loss the migration e2e exists to catch: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}

	// The workload. Zero downtime means the container never restarted.
	after, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the workload after adoption: %v", err)
	}
	if after.Status.Phase != corev1.PodRunning {
		t.Errorf("the workload is %s after adoption, want Running", after.Status.Phase)
	}
	if after.UID != uidBefore {
		t.Errorf("the pod's UID changed %s -> %s across adoption, so this is not the workload "+
			"that was running before it; restartCount below would read 0 on the replacement and "+
			"compare equal", uidBefore, after.UID)
	}
	if got := restartCount(after); got != restartsBefore {
		t.Errorf("restartCount went %d -> %d across adoption; the Tier 1 claim is that "+
			"adoption costs no restart at all", restartsBefore, got)
	}
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"echo still-writable > /data/marker && cat /data/marker"); err != nil ||
		!strings.Contains(stdout, "still-writable") {
		t.Errorf("the pod cannot write after adoption: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}

	// --- 7. PROJINHERIT is LIVE on a directory nothing paused. -------
	//
	// This is the half that separates adoption from a snapshot. The walk
	// above accounted what was already there; this proves the kernel
	// keeps accounting what arrives afterwards, on a directory whose
	// workload never stopped -- which is the property the zero-downtime claim
	// actually rests on. Without a live PROJINHERIT,
	// a migrated volume's reported usage would freeze at the moment of
	// adoption and drift silently away from the truth.
	usedBefore := volume.Status.UsedBytes
	const grownBy = 3 * mebibyte
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"dd if=/dev/urandom of=/data/tree/after-adoption.bin bs=1M count=3 conv=fsync"); err != nil {
		t.Fatalf("writing a further 3MiB from the still-running pod: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}
	// This waits for the agent's scheduled re-read rather than an event:
	// 60s by default (agent.DefaultResyncPeriod), 10s in this suite
	// (test/e2e/values.yaml).
	eventually(t, 4*time.Minute, fmt.Sprintf("LocalVolume/%s status.usedBytes to grow by the "+
		"3MiB written after adoption", pvName),
		func(ctx context.Context) (bool, string, error) {
			var grown v1alpha1.LocalVolume
			if err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &grown); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if grown.Status.UsedBytes >= usedBefore+grownBy {
				return true, "", nil
			}
			return false, fmt.Sprintf("usedBytes=%d, was %d before the write, want at least %d. "+
				"A frozen figure means PROJINHERIT is not on the directory and only the initial "+
				"walk was ever accounted (phase=%s)",
				grown.Status.UsedBytes, usedBefore, usedBefore+grownBy, grown.Status.Phase), nil
		})
}

// TestAdoptionRefusesAVolumeOutsideAnyPool is the containment refusal, and it is
// the COMMON case rather than an exotic one: it is what a DEFAULT upstream
// install produces. Upstream's default /opt/local-path-provisioner is on this node's root
// ext4 filesystem, where there are no project quotas and so no pool can
// be rooted.
func TestAdoptionRefusesAVolumeOutsideAnyPool(t *testing.T) {
	ctx := context.Background()

	installLegacyProvisioner(t)
	namespace := newNamespace(t)

	const claimName = "legacy-offxfs"
	const podName = "legacy-rootfs-writer"

	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, legacyClaim(namespace, claimName, legacyRootFSStorageClass), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the root-filesystem legacy PVC: %v", err)
	}
	t.Cleanup(func() { releaseLegacyVolume(t, namespace, podName, claimName) })

	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, podName, claimName), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the legacy workload: %v", err)
	}
	waitForRunning(t, namespace, podName)
	writeLegacyTree(t, namespace, podName)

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
	if pv.Spec.HostPath == nil || !strings.HasPrefix(pv.Spec.HostPath.Path, legacyRootFSPath+"/") {
		t.Fatalf("PV %s is not on %s (hostPath=%v); this test needs a volume genuinely outside "+
			"every pool, and one inside the pool would pass the refusal assertions by never "+
			"reaching them", pvName, legacyRootFSPath, pv.Spec.HostPath)
	}

	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, annotationAdopt)
	if _, err := clientset.CoreV1().PersistentVolumes().Patch(
		ctx, pvName, types.MergePatchType, []byte(patch), metav1.PatchOptions{},
	); err != nil {
		t.Fatalf("annotating PV %s for adoption: %v", pvName, err)
	}

	// --- The event, and what it has to say. ---------------
	//
	// An event rather than a condition, because a PersistentVolume has no
	// condition array of ours to write to and there is no object of ours
	// yet to carry a status -- so this event is the ONLY signal a refused
	// volume produces. It has to name every pool considered AND its path:
	// "the pool is misconfigured" sends
	// an operator to guess, "considered "default" at /var/lib/local-volume"
	// ends the investigation.
	var refusal *corev1.Event
	eventually(t, 3*time.Minute,
		fmt.Sprintf("a Warning/%s event on PV %s", refusalPathOutsideEveryPool, pvName),
		func(ctx context.Context) (bool, string, error) {
			// Listed across all namespaces on purpose: events on a
			// cluster-scoped object land in `default` by the recorder's
			// own convention, which is a detail of client-go rather than
			// a promise to this test.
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
				if event.Type == corev1.EventTypeWarning && event.Reason == refusalPathOutsideEveryPool {
					refusal = event
					return true, "", nil
				}
			}
			return false, fmt.Sprintf("events on the PV so far: %v", seen), nil
		})

	if !strings.Contains(refusal.Message, pv.Spec.HostPath.Path) {
		t.Errorf("the refusal event does not name the path it refused (%s): %q",
			pv.Spec.HostPath.Path, refusal.Message)
	}
	if !strings.Contains(refusal.Message, fmt.Sprintf("%q", e2ePoolName)) {
		t.Errorf("the refusal event does not name pool %q among those considered: %q; every "+
			"pool considered must be named", e2ePoolName, refusal.Message)
	}
	if !strings.Contains(refusal.Message, e2ePoolPath) {
		t.Errorf("the refusal event names a pool but not its PATH (%s): %q; both are required, "+
			"because a pool name alone does not tell an operator whether the fix is to move the "+
			"data or to repoint the pool", e2ePoolPath, refusal.Message)
	}

	// --- The refusal is inert. ---------------------------------------
	//
	// A window, not a point: the reconciler had already refused by the
	// time the event above appeared, so a single Get here would pass
	// against an implementation that creates the CR a moment later.
	consistently(t, 30*time.Second, "no LocalVolume to exist for the refused PV",
		func(ctx context.Context) (bool, string, error) {
			var created v1alpha1.LocalVolume
			err := crClient.Get(ctx, types.NamespacedName{Name: pvName}, &created)
			if err == nil {
				return false, fmt.Sprintf("LocalVolume/%s exists: path=%q phase=%s provenance=%s",
					pvName, created.Spec.Path, created.Status.Phase, created.Spec.Provenance), nil
			}
			if !apierrors.IsNotFound(err) {
				return false, "", err
			}
			// Also under any OTHER name: the CR is named after the PV, but a
			// regression that got the name wrong
			// would still have stamped a project onto ext4.
			var all v1alpha1.LocalVolumeList
			if err := crClient.List(ctx, &all); err != nil {
				return false, "", err
			}
			for i := range all.Items {
				if all.Items[i].Spec.Path == pv.Spec.HostPath.Path {
					return false, fmt.Sprintf("LocalVolume/%s was created for the refused path %q",
						all.Items[i].Name, all.Items[i].Spec.Path), nil
				}
			}
			return true, "", nil
		})

	// A refusal must also leave the PV RETRYABLE. Marking it adopted
	// would make the reconciler skip it forever, so an operator who later
	// creates the right pool would find a volume that never adopts and no
	// second event explaining why.
	refused, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-reading the refused PV: %v", err)
	}
	if _, ok := refused.Annotations[annotationAdoptedAt]; ok {
		t.Errorf("the refused PV carries %s; a refusal must not mark the volume done, or it can "+
			"never be adopted after the pool is fixed", annotationAdoptedAt)
	}

	// --- And it is not destructive. ----------------------------------
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the workload after the refusal: %v", err)
	}
	if pod.Status.Phase != corev1.PodRunning {
		t.Errorf("the workload is %s after a REFUSED adoption, want Running; a refusal must be "+
			"inert", pod.Status.Phase)
	}
	if stdout, stderr, err := shInPod(t, namespace, podName,
		"cd /data && md5sum -c manifest.md5"); err != nil {
		t.Errorf("md5sum -c failed after a REFUSED adoption: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}
}

// legacyClaim builds a 1Gi PVC against one of the fixture's classes.
func legacyClaim(namespace, name, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &class,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *resource.NewQuantity(gibibyte, resource.BinarySI),
				},
			},
		},
	}
}

// shInPod runs a shell script in the workload container.
func shInPod(t *testing.T, namespace, pod, script string) (string, string, error) {
	t.Helper()
	return execInPod(t, namespace, pod, "sh", "-c", script)
}

// restartCount sums the container restarts on a pod.
func restartCount(pod *corev1.Pod) int32 {
	var total int32
	for _, status := range pod.Status.ContainerStatuses {
		total += status.RestartCount
	}
	return total
}

// writeLegacyTree lays down the pre-existing data adoption has to
// account for: exactly 4+4+2 MiB across three files in two directories,
// plus a symlink, plus a FIFO, plus an md5 manifest of the regular files.
func writeLegacyTree(t *testing.T, namespace, pod string) {
	t.Helper()

	const script = `set -e
mkdir -p /data/tree/sub
dd if=/dev/urandom of=/data/tree/a.bin bs=1M count=4
dd if=/dev/urandom of=/data/tree/b.bin bs=1M count=4
dd if=/dev/urandom of=/data/tree/sub/c.bin bs=1M count=2
ln -s a.bin /data/tree/link-to-a
mkfifo /data/tree/pipe
cd /data && md5sum tree/a.bin tree/b.bin tree/sub/c.bin > /data/manifest.md5
sync
ls -la /data/tree`

	stdout, stderr, err := shInPod(t, namespace, pod, script)
	if err != nil {
		t.Fatalf("writing the legacy tree: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}
	// Checked by TYPE, not by name. `ls -la` prints the mode column
	// anyway, so asserting the leading `l` and `p` is free -- and a name
	// match alone would pass on a plain file called `pipe`, which
	// exercises nothing: the skip path is about the type.
	if !lsEntryOfType(stdout, 'l', "link-to-a") {
		t.Fatalf("the legacy tree has no SYMLINK named link-to-a, so the walk's skip path is "+
			"not exercised for symlinks:\n%s", stdout)
	}
	if !lsEntryOfType(stdout, 'p', "pipe") {
		t.Fatalf("the legacy tree has no FIFO named pipe, so the walk's skip path is not "+
			"exercised for FIFOs -- and it is the FIFO that makes a regression HANG rather "+
			"than mis-account (see this function's doc comment):\n%s", stdout)
	}
}

// lsEntryOfType reports whether `ls -la` output has a line for name whose
// mode column starts with the given type character.
func lsEntryOfType(listing string, kind byte, name string) bool {
	for _, line := range strings.Split(listing, "\n") {
		if len(line) > 0 && line[0] == kind && strings.Contains(line, name) {
			return true
		}
	}
	return false
}

// installLegacyProvisioner applies testdata/local-path-provisioner.yaml
// and removes it again afterwards.
func installLegacyProvisioner(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	objects := decodeFixture(t, legacyProvisionerFixture)

	// A drifted fixture must fail here, by name. This VM has no reachable
	// registry -- hack/lima-k3s.yaml pre-pulls both images for exactly
	// that reason -- so an image bumped past what the VM holds otherwise
	// surfaces as an ImagePullBackOff several minutes into a test that
	// mentions neither the image nor the pre-pull it drifted from.
	assertFixtureImages(t, objects)

	// Registered BEFORE anything is created: a partial apply (an
	// AlreadyExists halfway down the list) must still be torn down.
	t.Cleanup(func() { removeLegacyProvisioner(t, objects) })

	// A previous run's namespace may still be Terminating. Clear the
	// ground first rather than racing it, so a run following an
	// interrupted one re-installs without a hand cleanup.
	removeLegacyProvisioner(t, objects)

	for _, obj := range objects {
		if err := crClient.Create(ctx, obj); err != nil {
			t.Fatalf("creating %s/%s from the fixture: %v", obj.GetKind(), obj.GetName(), err)
		}
	}

	eventually(t, 3*time.Minute, "the upstream provisioner Deployment to have a ready replica",
		func(ctx context.Context) (bool, string, error) {
			deployment, err := clientset.AppsV1().Deployments(legacyNamespace).
				Get(ctx, "local-path-provisioner", metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("getting the Deployment: %v", err), nil
			}
			if deployment.Status.ReadyReplicas >= 1 {
				return true, "", nil
			}
			pods, _ := clientset.CoreV1().Pods(legacyNamespace).List(ctx, metav1.ListOptions{})
			var states []string
			for i := range pods.Items {
				states = append(states, fmt.Sprintf("%s=%s", pods.Items[i].Name, pods.Items[i].Status.Phase))
			}
			return false, fmt.Sprintf("readyReplicas=%d pods=%v", deployment.Status.ReadyReplicas, states), nil
		})
}

// removeLegacyProvisioner deletes every object the fixture created and
// waits for all of them to be gone.
func removeLegacyProvisioner(t *testing.T, objects []*unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()

	// Reverse order, so the Namespace goes last and its contents are not
	// deleted twice over.
	for i := len(objects) - 1; i >= 0; i-- {
		if err := crClient.Delete(ctx, objects[i]); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("deleting %s/%s: %v", objects[i].GetKind(), objects[i].GetName(), err)
		}
	}

	for _, obj := range objects {
		probe := &unstructured.Unstructured{}
		probe.SetGroupVersionKind(obj.GroupVersionKind())
		key := client.ObjectKeyFromObject(obj)
		kind, name := obj.GetKind(), obj.GetName()
		pollUntil(t, 3*time.Minute, fmt.Sprintf("%s/%s to be gone", kind, name),
			func(ctx context.Context) (bool, string) {
				err := crClient.Get(ctx, key, probe)
				if apierrors.IsNotFound(err) {
					return true, ""
				}
				if err != nil {
					return false, fmt.Sprintf("getting it: %v", err)
				}
				return false, fmt.Sprintf("still present (deletionTimestamp=%v)",
					probe.GetDeletionTimestamp())
			})
	}
}

// releaseLegacyVolume tears one legacy volume down in the only order that leaves
// nothing behind: workload, then claim, then PV, then LocalVolume.
func releaseLegacyVolume(t *testing.T, namespace, podName, claimName string) {
	t.Helper()
	ctx := context.Background()

	// Re-read rather than passed in, so this still works when the test
	// failed before the claim ever bound.
	var pvName string
	if pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, claimName, metav1.GetOptions{}); err == nil {
		pvName = pvc.Spec.VolumeName
	}

	if err := clientset.CoreV1().Pods(namespace).
		Delete(ctx, podName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting the legacy workload: %v", err)
	}
	pollUntil(t, 3*time.Minute, fmt.Sprintf("pod %s/%s to be gone", namespace, podName),
		func(ctx context.Context) (bool, string) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err)
			}
			return false, "phase=" + string(pod.Status.Phase)
		})

	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Delete(ctx, claimName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting the legacy PVC: %v", err)
	}

	if pvName == "" {
		return
	}
	pollUntil(t, 5*time.Minute, fmt.Sprintf("PersistentVolume %s to be gone", pvName),
		func(ctx context.Context) (bool, string) {
			pv, err := clientset.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, ""
			}
			if err != nil {
				return false, fmt.Sprintf("getting it: %v", err)
			}
			return false, "phase=" + string(pv.Status.Phase)
		})

	volume := &v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: pvName}}
	if err := crClient.Delete(ctx, volume); err != nil && !apierrors.IsNotFound(err) {
		t.Errorf("deleting adopted LocalVolume %s: %v", pvName, err)
	}
	pollUntil(t, 3*time.Minute, fmt.Sprintf("LocalVolume %s to be gone", pvName),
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

// decodeFixture splits the multi-document fixture into objects.
func decodeFixture(t *testing.T, manifest []byte) []*unstructured.Unstructured {
	t.Helper()

	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	var objects []*unstructured.Unstructured
	for {
		content := map[string]any{}
		err := decoder.Decode(&content)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decoding the provisioner fixture: %v", err)
		}
		if len(content) == 0 {
			// A document that is only comments.
			continue
		}
		objects = append(objects, &unstructured.Unstructured{Object: content})
	}
	if len(objects) == 0 {
		t.Fatalf("the provisioner fixture decoded to no objects at all")
	}
	return objects
}

// assertFixtureImages pins the fixture's images to the constants
// hack/lima-k3s.yaml pre-pulls. See installLegacyProvisioner for why this
// is checked before anything is applied.
func assertFixtureImages(t *testing.T, objects []*unstructured.Unstructured) {
	t.Helper()

	var found bool
	for _, obj := range objects {
		if obj.GetKind() != "Deployment" {
			continue
		}
		containers, _, err := unstructured.NestedSlice(obj.Object,
			"spec", "template", "spec", "containers")
		if err != nil || len(containers) == 0 {
			t.Fatalf("the fixture's Deployment has no readable containers: %v", err)
		}
		// Two-value form. quota_test.go's PV-source guard states the
		// standard in as many words: a panic here takes the whole
		// suite's output with it, where a Fatalf names the object that
		// is actually wrong.
		container, ok := containers[0].(map[string]any)
		if !ok {
			t.Fatalf("the fixture's Deployment has a first container of type %T, not a mapping",
				containers[0])
		}
		image, _, _ := unstructured.NestedString(container, "image")
		if image != legacyProvisionerImage {
			t.Fatalf("the fixture pins the provisioner to %q but legacyProvisionerImage is %q; "+
				"one of the two was bumped without the other, and hack/lima-k3s.yaml pre-pulls "+
				"only the latter", image, legacyProvisionerImage)
		}
		found = true
	}
	if !found {
		t.Fatalf("the fixture contains no Deployment, so the provisioner image was never checked")
	}

	// The helper pod is upstream's, and upstream says bare `busybox` --
	// i.e.:latest from Docker Hub, which this VM cannot reach.
	found = false
	for _, obj := range objects {
		if obj.GetKind() != "ConfigMap" || obj.GetName() != legacyConfigMapName {
			continue
		}
		found = true
		helper, ok, _ := unstructured.NestedString(obj.Object, "data", "helperPod.yaml")
		if !ok {
			t.Fatalf("ConfigMap %s carries no data.helperPod.yaml, so the helper pod would run "+
				"upstream's default bare `busybox` from a registry this VM cannot reach",
				legacyConfigMapName)
		}
		if !strings.Contains(helper, "image: "+workloadImage) {
			t.Fatalf("the fixture's helperPod.yaml does not pin its image to %q, so the setup "+
				"and teardown scripts would need a registry this VM cannot reach:\n%s",
				workloadImage, helper)
		}
	}
	if !found {
		t.Fatalf("the fixture contains no ConfigMap named %s, so the provisioner has no config "+
			"and no helper pod at all", legacyConfigMapName)
	}
}

// pollUntil is eventually's non-fatal twin, for cleanup paths.
func pollUntil(
	t *testing.T,
	timeout time.Duration,
	what string,
	condition func(context.Context) (bool, string),
) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	last := "(nothing observed)"
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		done, observed := condition(ctx)
		cancel()
		if done {
			return
		}
		if observed != "" {
			last = observed
		}
		if time.Now().After(deadline) {
			t.Errorf("timed out after %s waiting for %s\nlast observed: %s", timeout, what, last)
			return
		}
		time.Sleep(2 * time.Second)
	}
}
