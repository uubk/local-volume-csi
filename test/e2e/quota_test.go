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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const gibibyte = 1 << 30

// claim builds a 1Gi PVC against this driver's StorageClass.
func claim(namespace, name string) *corev1.PersistentVolumeClaim {
	class := storageClassName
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

// consumer builds a pod that mounts the claim at /data and stays up.
func consumer(namespace, name, claimName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:         "writer",
				Image:        workloadImage,
				Command:      []string{"sleep", "3600"},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}},
			}},
			Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claimName,
					},
				},
			}},
		},
	}
}

// waitForRunning blocks until the pod is Running, reporting its phase
// and container statuses on timeout.
func waitForRunning(t *testing.T, namespace, name string) *corev1.Pod {
	t.Helper()
	var running *corev1.Pod
	eventually(t, 5*time.Minute, fmt.Sprintf("pod %s/%s to be Running", namespace, name),
		func(ctx context.Context) (bool, string, error) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return false, fmt.Sprintf("getting the pod: %v", err), nil
			}
			if pod.Status.Phase == corev1.PodRunning {
				running = pod
				return true, "", nil
			}
			return false, podSummary(ctx, pod), nil
		})
	return running
}

// TestPodWritingPastItsQuotaGetsENOSPCWhileThePoolHasSpace is spec
// The suite's first row and the whole point of the node agent.
func TestPodWritingPastItsQuotaGetsENOSPCWhileThePoolHasSpace(t *testing.T) {
	ctx := context.Background()
	namespace := newNamespace(t)

	// --- 1. The claim must NOT bind before a consumer exists. -------
	//
	// Catches a StorageClass with Immediate binding, which forfeits
	// The affinity guarantee: the volume would be pinned to a node the
	// scheduler never agreed to, and the symptom appears much later as
	// an unschedulable pod for reasons that point nowhere near here.
	//
	// This is a claim about something NOT happening, so it is checked
	// over a window. A single point-in-time read would pass against
	// Immediate binding simply by being faster than the provisioner.
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, claim(namespace, "data"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the PVC: %v", err)
	}
	consistently(t, 20*time.Second, "the PVC to stay Pending with no consumer",
		func(ctx context.Context) (bool, string, error) {
			pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
				Get(ctx, "data", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			if pvc.Status.Phase == corev1.ClaimPending && pvc.Spec.VolumeName == "" {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s volumeName=%q (WaitForFirstConsumer is not in effect)",
				pvc.Status.Phase, pvc.Spec.VolumeName), nil
		})

	// --- 2. With a consumer, it binds, and the PV is pinned. --------
	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, "writer", "data"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the pod: %v", err)
	}
	pod := waitForRunning(t, namespace, "writer")
	nodeName := pod.Spec.NodeName
	if nodeName == "" {
		t.Fatalf("the pod is Running with no node name")
	}

	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Get(ctx, "data", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting the bound PVC: %v", err)
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		t.Fatalf("PVC phase = %s, want Bound", pvc.Status.Phase)
	}

	pv, err := clientset.CoreV1().PersistentVolumes().
		Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting the PV: %v", err)
	}

	// Catches a driver returning no accessible_topology: the PV would
	// carry no node affinity, and any node could try to mount a
	// directory that exists on exactly one of them.
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		t.Fatalf("PV %s has no node affinity; node pinning is not in effect", pv.Name)
	}
	var pinned []string
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key == "kubernetes.io/hostname" {
				pinned = append(pinned, expr.Values...)
			}
		}
	}
	if len(pinned) != 1 || pinned[0] != nodeName {
		t.Errorf("PV node affinity pins %v, but the pod runs on %q", pinned, nodeName)
	}

	// --- 3. The LocalVolume CR is Ready and owned by that node. -----
	//
	// awaitAndRespond (internal/controller/csi/create.go) returns the CR's name as the
	// CSI volume ID, so the PV's volumeHandle IS the LocalVolume name.
	// Guard before dereferencing: a PV with a nil CSI source would panic
	// the test binary and take the whole suite's output with it, where a
	// Fatalf names the object that is actually wrong.
	if pv.Spec.CSI == nil {
		t.Fatalf("PV %s has no CSI source; it was not provisioned by this driver", pv.Name)
	}
	volumeID := pv.Spec.CSI.VolumeHandle
	var volume v1alpha1.LocalVolume
	eventually(t, 2*time.Minute, fmt.Sprintf("LocalVolume/%s to be Ready", volumeID),
		func(ctx context.Context) (bool, string, error) {
			if err := crClient.Get(ctx, types.NamespacedName{Name: volumeID}, &volume); err != nil {
				return false, fmt.Sprintf("getting the LocalVolume: %v", err), nil
			}
			if volume.Status.Phase == v1alpha1.VolumePhaseReady {
				return true, "", nil
			}
			return false, fmt.Sprintf("phase=%s projectID=%d appliedQuotaBytes=%d",
				volume.Status.Phase, volume.Status.ProjectID, volume.Status.AppliedQuotaBytes), nil
		})
	if volume.Spec.NodeID != nodeName {
		t.Errorf("LocalVolume %s is owned by node %q, but the pod runs on %q",
			volumeID, volume.Spec.NodeID, nodeName)
	}

	// --- 4. A write WITHIN the quota succeeds. ----------------------
	//
	// Catches bhard set far too low, or applied to the wrong project
	// ID. Without this half, an implementation that quotas everything
	// to zero would pass step 5 perfectly.
	stdout, stderr, err := execInPod(t, namespace, "writer",
		"dd", "if=/dev/zero", "of=/data/small", "bs=1M", "count=512", "conv=fsync")
	if err != nil {
		t.Fatalf("writing 512MiB into a 1Gi volume failed: %v\nstdout: %s\nstderr: %s",
			err, stdout, stderr)
	}

	// --- 5. A write PAST the quota fails with ENOSPC. ---------------
	//
	// THE assertion. Catches no quota being applied at all: the pool
	// is a 4 GiB filesystem, so an unquota'd 2 GiB write simply
	// succeeds and nothing else in this test would notice.
	//
	// conv=fsync matters. XFS delayed allocation can let write(2)
	// return success and surface the quota failure at writeback, so a
	// dd without an explicit sync can exit 0 on a volume that is over
	// its limit.
	stdout, stderr, err = execInPod(t, namespace, "writer",
		"dd", "if=/dev/zero", "of=/data/big", "bs=1M", "count=2048", "conv=fsync")
	if err == nil {
		t.Fatalf("wrote 2GiB into a 1Gi volume and it SUCCEEDED; no quota is being enforced\n"+
			"stdout: %s\nstderr: %s", stdout, stderr)
	}
	if !strings.Contains(stderr, "No space left on device") {
		t.Fatalf("the over-quota write failed with %v, but stderr does not report ENOSPC.\n"+
			"stderr: %s\n"+
			"XFS project quotas return ENOSPC rather than EDQUOT -- measured on Linux 6.8 and "+
			"pinned by internal/linux/quota/enforcement_test.go. If this says 'Disk quota exceeded', "+
			"the limit was applied as a USER or GROUP quota rather than a project quota.",
			err, stderr)
	}

	// --- 6. The pool still has room, and proves it. -----------------
	//
	// The design principle: volume-full and node-full are different
	// events. Without this the test cannot distinguish quota
	// enforcement from a genuinely exhausted filesystem -- which is
	// exactly the requirement already placed on the loopback
	// suite one layer down, and it applies with more force here
	// because the pool is shared with the node.
	//
	// The pool is looked up BY NAME, not by index.
	// A node hosting two pools reports both, which is why findPoolStatus
	// (internal/controller/csi/admit.go) never reads pools[0]. The same
	// holds here -- a second pool on this node would make step 6 report on
	// whichever entry happened to be first, and a headroom assertion
	// against the wrong pool is a green result that means nothing. The
	// name comes from the LocalVolume the driver actually placed, so it
	// cannot drift from test/e2e/values.yaml either.
	var lvn v1alpha1.LocalVolumeNode
	if err := crClient.Get(ctx, types.NamespacedName{Name: nodeName}, &lvn); err != nil {
		t.Fatalf("getting LocalVolumeNode/%s: %v", nodeName, err)
	}
	var pool *v1alpha1.PoolStatus
	var reported []string
	for i := range lvn.Status.Pools {
		reported = append(reported, lvn.Status.Pools[i].Name)
		if lvn.Status.Pools[i].Name == volume.Spec.PoolName {
			pool = &lvn.Status.Pools[i]
		}
	}
	if pool == nil {
		t.Fatalf("LocalVolume/%s was placed in pool %q, but LocalVolumeNode/%s reports %v; "+
			"the pool this test is about is not being reported at all",
			volumeID, volume.Spec.PoolName, nodeName, reported)
	}

	requirePoolSize(t, ctx, nodeName)

	// The arithmetic, re-derived for the 4 GiB pool (2026-09-20). The pool
	// reports totalBytes of 4032 MiB. At this point one 1 Gi volume is
	// reserved -- at the default overcommitPercent of 100, so 1024 MiB of
	// headroom -- and about 1 GiB has actually been written into it, giving
	// allocatableBytes of roughly 2.83 GiB by
	// internal/node/agent/capacity.go's min(availBytes, limit - reserved -
	// allocated).
	//
	// Half the pool is the floor: ~850 MiB of real margin, and it moves
	// with poolSizeGi rather than needing to be re-derived by hand the next
	// time the pool is resized. The previous literal 4 GiB floor was
	// margin-with-a-number at 8 GiB and unsatisfiable at 4 -- totalBytes is
	// 4032 MiB, below 4096, so no allocation at all would have cleared it.
	if pool.AllocatableBytes < poolSizeGi*gibibyte/2 {
		t.Errorf("pool %q reports allocatableBytes=%d, under the %d GiB floor; the volume hit its "+
			"own quota but the POOL looks full too, so this test cannot tell the two apart",
			pool.Name, pool.AllocatableBytes, poolSizeGi/2)
	}

	// And prove it behaviourally, not only by reading our own status:
	// a second volume on the same pool must provision and mount.
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).
		Create(ctx, claim(namespace, "second"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the second PVC: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).
		Create(ctx, consumer(namespace, "second-writer", "second"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the second pod: %v", err)
	}
	waitForRunning(t, namespace, "second-writer")
}
