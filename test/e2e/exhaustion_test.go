//go:build e2e

// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// internal/policy/exhaustion's constants and internal/node/agent's
// CapacityCritical condition type, restated (this package imports no
// internal/ package -- see orphan_test.go). A rename there is caught by
// this test failing, not by a unit test.
const (
	outOfSpaceTaint          = "localvolume.k8s.maxf.dev/out-of-space"
	scaleDownAnnotation      = "cluster-autoscaler.kubernetes.io/scale-down-disabled"
	scaleDownByAnnotation    = "localvolume.k8s.maxf.dev/scale-down-protection-by"
	capacityCriticalType     = "CapacityCritical"
	evPoolNearFull           = "PoolNearFull"
	evPoolUsageRecovered     = "PoolUsageRecovered"
	evOutOfSpaceTainted      = "OutOfSpaceTainted"
	evOutOfSpaceTaintRemoved = "OutOfSpaceTaintRemoved"
	evVolumeNearFull         = "VolumeNearFull"
)

// The fill arithmetic, derived from poolSizeGi and measured against a real
// 4 GiB prjquota XFS on 2026-09-20. A 4 GiB image reports totalBytes of
// 4032 MiB and 3922 MiB available when empty; requirePoolSize pins the
// first of those before any of this runs.
//
// A SIX-way coupled set, not five -- the sixth was missing from the
// original derivation and cost a live-VM run a one-minute timeout to
// find. internal/policy/exhaustion/fullness.go computes a volume's
// fullness as the INTEGER percentage used*100/requested, and
// api/v1alpha1's LocalVolumePool defaults volumeEventThresholdsPercent to
// {75, 90, 95, 100} -- so A must cross 75% of ITS OWN REQUEST, not merely
// approach the pool's wall, or step 4's "VolumeNearFull on claim a"
// assertion times out watching an event that can never fire. Integer
// truncation is the trap that made this easy to miss: fillAMiB of 2300
// against fillClaimAGi's 3072 MiB is 2300*100/3072 = 74.87%, which
// truncates to 74 and never reaches the threshold at all -- one point,
// four MiB, and the assertion fails with no hint that a percentage is
// even involved.
//
//	fillClaimAGi (3 Gi = 3072 MiB) > fillAMiB (2400)        A's own quota never binds (margin 672 MiB)
//	fillAMiB*100/3072 = 2400*100/3072 = 78                  A crosses the 75% VolumeNearFull threshold
//	  78 >= 75, and 78 < 90 (the next threshold)            HeldLevel holds at 75, so the event message
//	                                                         matches the literal "threshold 75" (line ~395;
//	                                                         margin 12 points, not 22)
//	fillAMiB + fillBMiB (4448) > 3922 available              the pool stops B (margin 526 MiB)
//	fillBMiB (2048) > 3922 - 2400 = 1522                     B does not finish (margin 526 MiB)
//	fillClaimBGi (2 Gi = 2048 MiB) > 1522                    B is inside its OWN limit (margin 526 MiB)
//	2400*100/4032 = 59 > 50                                  recovery clears 50% (margin 9 points)
//
// B lands at 1522/2048 = 74% of ITS OWN request when it fails -- under
// the same 75% threshold, so it emits no VolumeNearFull of its own. That
// is not an oversight: the only volume-event assertion in this file is
// scoped to claim a (step 4), and B failing on the POOL's wall while
// sitting comfortably under its OWN near-full threshold is the
// volume-full/pool-full distinction this whole scenario exists to draw --
// sharper for B not needing its own threshold crossed, not weaker.
//
// Change any one of these six and re-derive the rest -- three later
// assertions read them directly, and a fourth (VolumeNearFull) silently
// depends on the second.
const (
	fillClaimAGi     = 3
	fillClaimBGi     = 2
	fillAMiB         = 2400
	fillBMiB         = 2048
	overcommitPct    = "200"
	fillDwellSecs    = 15
	overcommitSCName = "local-path-overcommit"
)

// requireHostFree refuses to run a test that will allocate the sparse
// pool image on a host without the room for it (hack/lima-k3s.yaml's
// warning). The suite runs on the host, so this is a
// statfs of the home directory the VM's disk lives under.
func requireHostFree(t *testing.T, bytes uint64) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("home dir: %v", err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(home, &st); err != nil {
		t.Fatalf("statfs %s: %v", home, err)
	}
	if free := uint64(st.Bavail) * uint64(st.Bsize); free < bytes {
		t.Fatalf("host has %d bytes free under %s, need %d: the fill allocates the %d GiB sparse pool image for real", free, home, bytes, poolSizeGi)
	}
}

func sizedClaim(namespace, name, class string, gi int64) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &class,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(gi*gibibyte, resource.BinarySI)}},
		},
	}
}

// writerPod is consumer() with a one-second termination grace, so the
// taint manager's delete completes inside the wait, and an optional
// toleration for our taint (the Succeeded trap pod must schedule onto
// the tainted node).
func writerPod(namespace, name, claimName string, command []string, tolerate bool) *corev1.Pod {
	grace := int64(1)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: &grace,
			RestartPolicy:                 corev1.RestartPolicyNever,
			Containers: []corev1.Container{{Name: "writer", Image: workloadImage, Command: command,
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}}},
			Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}}}},
		},
	}
	if tolerate {
		pod.Spec.Tolerations = []corev1.Toleration{{Key: outOfSpaceTaint, Operator: corev1.TolerationOpExists}}
	}
	return pod
}

// setPoolExhaustion patches ONLY the policy and the dwell (a merge patch
// on a nested object merges fields) and reads them back, in
// setPoolOrphanPolicy's shape.
func setPoolExhaustion(name string, policy v1alpha1.OutOfSpacePolicy, dwellSeconds int32) error {
	ctx := context.Background()
	patch := fmt.Sprintf(`{"spec":{"exhaustion":{"outOfSpacePolicy":%q,"minTaintDurationSeconds":%d}}}`, policy, dwellSeconds)
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := crClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("patching: %w", err)
	}
	var observed v1alpha1.LocalVolumePool
	if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &observed); err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	if observed.Spec.Exhaustion == nil || observed.Spec.Exhaustion.OutOfSpacePolicy != policy ||
		observed.Spec.Exhaustion.MinTaintDurationSeconds != dwellSeconds {
		return fmt.Errorf("the patch did not stick: exhaustion is %+v, want %s/%d -- a nil block means the cluster serves a CRD without it (make e2e-deploy)",
			observed.Spec.Exhaustion, policy, dwellSeconds)
	}
	return nil
}

func nodeEvents(ctx context.Context, node string) ([]corev1.Event, error) {
	list, err := clientset.CoreV1().Events("").List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=Node,involvedObject.name=" + node})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func hasEvent(events []corev1.Event, eventType, reason string) *corev1.Event {
	for i := range events {
		if events[i].Type == eventType && events[i].Reason == reason {
			return &events[i]
		}
	}
	return nil
}

func ourTaintOn(node *corev1.Node) *corev1.Taint {
	for i := range node.Spec.Taints {
		if node.Spec.Taints[i].Key == outOfSpaceTaint {
			return &node.Spec.Taints[i]
		}
	}
	return nil
}

// exhaustionLeftovers names what the namespace still holds on the node:
// its LocalVolumes, pods and claims, each with its phase.
func exhaustionLeftovers(ctx context.Context, namespace string) string {
	var volumes []string
	var lv v1alpha1.LocalVolumeList
	if err := crClient.List(ctx, &lv); err != nil {
		volumes = append(volumes, "listing: "+err.Error())
	}
	for i := range lv.Items {
		if claim := lv.Items[i].Spec.Claim; claim != nil && claim.Namespace == namespace {
			volumes = append(volumes, fmt.Sprintf("%s=%s", lv.Items[i].Name, lv.Items[i].Status.Phase))
		}
	}
	var pods []string
	if list, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{}); err != nil {
		pods = append(pods, "listing: "+err.Error())
	} else {
		for i := range list.Items {
			pods = append(pods, fmt.Sprintf("%s=%s(deleting=%t)", list.Items[i].Name, list.Items[i].Status.Phase, !list.Items[i].DeletionTimestamp.IsZero()))
		}
	}
	var claims []string
	if list, err := clientset.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{}); err != nil {
		claims = append(claims, "listing: "+err.Error())
	} else {
		for i := range list.Items {
			claims = append(claims, fmt.Sprintf("%s=%s(finalizers=%v)", list.Items[i].Name, list.Items[i].Status.Phase, list.Items[i].Finalizers))
		}
	}
	return fmt.Sprintf("localVolumes=%v pods=%v claims=%v", volumes, pods, claims)
}

func poolStatusOf(t *testing.T, ctx context.Context, node, pool string) *v1alpha1.PoolStatus {
	t.Helper()
	var lvn v1alpha1.LocalVolumeNode
	if err := crClient.Get(ctx, types.NamespacedName{Name: node}, &lvn); err != nil {
		t.Fatalf("getting LocalVolumeNode/%s: %v", node, err)
	}
	for i := range lvn.Status.Pools {
		if lvn.Status.Pools[i].Name == pool {
			return &lvn.Status.Pools[i]
		}
	}
	t.Fatalf("LocalVolumeNode/%s reports no pool %q", node, pool)
	return nil
}

// TestPoolExhaustionTaintsEvictsAndRecovers is the three
// exhaustion rows in one fill: fill the pool
// through two compliant volumes under overcommit; CapacityCritical, the
// PoolNearFull and OutOfSpaceTainted events with the report, the
// VolumeNearFull event in the TENANT'S namespace, the NoSchedule taint
// with timeAdded, the scale-down annotation, a third pod that pends behind
// the taint; then NoExecute, which DELETES the writer pods (open
// question, measured); then the trap -- a Succeeded pod holds
// the claim's deletion -- and the recovery: free space back, the taint
// gone after the dwell, the Normal events, the system pods back.
func TestPoolExhaustionTaintsEvictsAndRecovers(t *testing.T) {
	requireHostFree(t, 2*poolSizeGi<<30)
	ctx := context.Background()

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) != 1 {
		t.Fatalf("this scenario needs exactly one node (a taint on the only node is what makes the third pod pend); got %d, err %v", len(nodes.Items), err)
	}
	nodeName := nodes.Items[0].Name
	requirePoolSize(t, ctx, nodeName)

	// --- cleanups, registered in REVERSE order of execution ---------
	// (LIFO): the protection check runs LAST, after the namespace's
	// volumes are gone; the pool restore and the class delete before it;
	// the namespace's foreground delete FIRST.
	var namespace string // set once the namespace exists; read by the cleanup check
	t.Cleanup(func() {
		pollUntil(t, 3*time.Minute, "scale-down protection to clear once the last volume is gone",
			func(ctx context.Context) (bool, string) {
				node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
				if err != nil {
					return false, err.Error()
				}
				_, protected := node.Annotations[scaleDownAnnotation]
				taint := ourTaintOn(node)
				if !protected && taint == nil && node.Annotations[scaleDownByAnnotation] == "" {
					return true, ""
				}
				return false, fmt.Sprintf("protected=%t owner=%q taint=%+v; %s",
					protected, node.Annotations[scaleDownByAnnotation], taint, exhaustionLeftovers(ctx, namespace))
			})
	})
	t.Cleanup(func() {
		if err := setPoolExhaustion(e2ePoolName, v1alpha1.OutOfSpaceDisabled, 300); err != nil {
			t.Errorf("restoring the SHARED pool's exhaustion policy: %v", err)
		}
	})
	t.Cleanup(func() {
		_ = clientset.StorageV1().StorageClasses().Delete(context.Background(), overcommitSCName, metav1.DeleteOptions{})
	})
	ns, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "lv-e2e-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating a namespace: %v", err)
	}
	namespace = ns.Name
	t.Cleanup(func() {
		policy := metav1.DeletePropagationForeground
		if err := clientset.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil {
			t.Logf("deleting namespace %s: %v", namespace, err)
		}
	})
	// Runs FIRST of all the cleanups. A pod wedged in ContainerCreating
	// holds its claim's pvc-protection finalizer, the claim holds the
	// volume, and a pool that stays full fails every test after this one
	// (2026-11-04, run 41814498437: the trap pod never left Pending, and
	// five later tests timed out behind the full pool and the taint).
	// Grace 0 drops that hold without waiting on the kubelet. A passing
	// run has no pods left here.
	t.Cleanup(func() {
		zero := int64(0)
		if err := clientset.CoreV1().Pods(namespace).DeleteCollection(context.Background(),
			metav1.DeleteOptions{GracePeriodSeconds: &zero}, metav1.ListOptions{}); err != nil {
			t.Logf("force-deleting the pods left in %s: %v", namespace, err)
		}
	})

	// --- 1. The overcommit class and the policy. ----------------------
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingWaitForFirstConsumer
	expansion := true
	if _, err := clientset.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: overcommitSCName}, Provisioner: driverName,
		ReclaimPolicy: &reclaim, VolumeBindingMode: &binding, AllowVolumeExpansion: &expansion,
		Parameters: map[string]string{"pool": e2ePoolName, "overcommitPercent": overcommitPct},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the overcommit StorageClass: %v", err)
	}
	if err := setPoolExhaustion(e2ePoolName, v1alpha1.OutOfSpaceNoSchedule, fillDwellSecs); err != nil {
		t.Fatalf("setting the pool to NoSchedule: %v", err)
	}

	// --- 2. Two claims, two writers; both admit under overcommit. -----
	for _, c := range []struct {
		name string
		gi   int64
	}{{"a", fillClaimAGi}, {"b", fillClaimBGi}} {
		if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, sizedClaim(namespace, c.name, overcommitSCName, c.gi), metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating claim %s: %v", c.name, err)
		}
		if _, err := clientset.CoreV1().Pods(namespace).Create(ctx, writerPod(namespace, "writer-"+c.name, c.name, []string{"sleep", "3600"}, false), metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating writer-%s: %v", c.name, err)
		}
	}
	waitForRunning(t, namespace, "writer-a")
	waitForRunning(t, namespace, "writer-b")
	eventually(t, 2*time.Minute, "the pool to book 2.5Gi for 5Gi requested (overcommit 200)",
		func(ctx context.Context) (bool, string, error) {
			pool := poolStatusOf(t, ctx, nodeName, e2ePoolName)
			return pool.AllocatedBytes == int64(fillClaimAGi+fillClaimBGi)*gibibyte/2, fmt.Sprintf("allocatedBytes=%d", pool.AllocatedBytes), nil
		})

	// --- 3. The fill: A inside its quota, B into the pool's wall. -----
	// Set EOF before writing: XFS can charge speculative blocks beyond EOF
	// on an extending write, pushing A past the expected 75% warning level.
	if _, stderr, err := execInPod(t, namespace, "writer-a", "truncate", "-s", fmt.Sprintf("%dM", fillAMiB), "/data/fill"); err != nil {
		t.Fatalf("sizing A's fill file: %v\n%s", err, stderr)
	}
	if _, stderr, err := execInPod(t, namespace, "writer-a", "dd", "if=/dev/zero", "of=/data/fill", "bs=1M", fmt.Sprintf("count=%d", fillAMiB), "conv=notrunc,fsync"); err != nil {
		t.Fatalf("A's %dMiB write must succeed inside its %dGi quota: %v\n%s", fillAMiB, fillClaimAGi, err, stderr)
	}
	_, stderr, err := execInPod(t, namespace, "writer-b", "dd", "if=/dev/zero", "of=/data/fill", "bs=1M", fmt.Sprintf("count=%d", fillBMiB), "conv=fsync")
	if err == nil {
		t.Fatalf("B's %dMiB write succeeded; the pool was not full -- re-derive the arithmetic against totalBytes=%d",
			fillBMiB, poolStatusOf(t, ctx, nodeName, e2ePoolName).TotalBytes)
	}
	if !strings.Contains(stderr, "No space left on device") {
		t.Fatalf("B's write failed for another reason:\n%s", stderr)
	}
	// The distinction, measured: B is inside its OWN limit; the POOL is what is full.
	eventually(t, 3*time.Minute, "B's usage to publish under its 2Gi limit and the pool under 5% free",
		func(ctx context.Context) (bool, string, error) {
			var lv v1alpha1.LocalVolumeList
			if err := crClient.List(ctx, &lv); err != nil {
				return false, "", err
			}
			var bUsed int64 = -1
			for i := range lv.Items {
				if lv.Items[i].Spec.Claim != nil && lv.Items[i].Spec.Claim.Namespace == namespace && lv.Items[i].Spec.Claim.Name == "b" {
					bUsed = lv.Items[i].Status.UsedBytes
				}
			}
			pool := poolStatusOf(t, ctx, nodeName, e2ePoolName)
			freePct := pool.FilesystemAvailBytes * 100 / pool.TotalBytes
			ok := bUsed > 0 && bUsed < int64(fillClaimBGi)*gibibyte && freePct < 5
			return ok, fmt.Sprintf("bUsed=%d free=%d%%", bUsed, freePct), nil
		})

	// --- 4. The signals. ----------------------------------------------
	eventually(t, 3*time.Minute, "CapacityCritical True on the LocalVolumeNode",
		func(ctx context.Context) (bool, string, error) {
			var lvn v1alpha1.LocalVolumeNode
			if err := crClient.Get(ctx, types.NamespacedName{Name: nodeName}, &lvn); err != nil {
				return false, "", err
			}
			c := meta.FindStatusCondition(lvn.Status.Conditions, capacityCriticalType)
			return c != nil && c.Status == metav1.ConditionTrue, fmt.Sprintf("%+v", c), nil
		})
	var taintedAt time.Time
	eventually(t, 3*time.Minute, "the NoSchedule taint with timeAdded and driver-owned scale-down protection",
		func(ctx context.Context) (bool, string, error) {
			node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			taint := ourTaintOn(node)
			if taint == nil || taint.Effect != corev1.TaintEffectNoSchedule || taint.Value != e2ePoolName || taint.TimeAdded == nil {
				return false, fmt.Sprintf("taint=%+v", taint), nil
			}
			taintedAt = taint.TimeAdded.Time
			if node.Annotations[scaleDownAnnotation] != "true" || node.Annotations[scaleDownByAnnotation] != "local-volume-csi" {
				return false, fmt.Sprintf("protection=%q owner=%q", node.Annotations[scaleDownAnnotation], node.Annotations[scaleDownByAnnotation]), nil
			}
			return true, "", nil
		})
	pollUntil(t, 60*time.Second, "PoolNearFull and OutOfSpaceTainted on the Node, with the report",
		func(ctx context.Context) (bool, string) {
			events, err := nodeEvents(ctx, nodeName)
			if err != nil {
				return false, err.Error()
			}
			near := hasEvent(events, corev1.EventTypeWarning, evPoolNearFull)
			tainted := hasEvent(events, corev1.EventTypeWarning, evOutOfSpaceTainted)
			if near == nil || tainted == nil {
				return false, fmt.Sprintf("saw %v", typedReasonsOf(events))
			}
			for _, want := range []string{"top consumers:", "reclaimPolicy Delete", "held by 0 retained volumes", "https://localvolume.k8s.maxf.dev/docs/runbooks/exhaustion/"} {
				if !strings.Contains(tainted.Message, want) {
					return false, fmt.Sprintf("OutOfSpaceTainted message lacks %q: %s", want, tainted.Message)
				}
			}
			if strings.Contains(tainted.Message, "ADOPTED") {
				return false, "a Native volume was marked ADOPTED: " + tainted.Message
			}
			return true, ""
		})
	// Three minutes where the Node events above get one: the controller
	// judges volume fullness only on a LocalVolumeNode change (its
	// reconciler drops LocalVolume updates by predicate), and the agent
	// re-reads the pool and each volume on two independent timers (60s
	// by default, 10s here via test/e2e/values.yaml). When A's usage
	// lands after the pool tick that applied the taint, the event waits
	// for the NEXT pool tick -- a full period plus propagation -- which
	// a 60s window at the default period met by a few seconds and
	// missed on 2026-11-04.
	pollUntil(t, 3*time.Minute, "VolumeNearFull on claim a, in the tenant's namespace",
		func(ctx context.Context) (bool, string) {
			list, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.kind=PersistentVolumeClaim,involvedObject.name=a"})
			if err != nil {
				return false, err.Error()
			}
			e := hasEvent(list.Items, corev1.EventTypeWarning, evVolumeNearFull)
			if e == nil {
				return false, fmt.Sprintf("saw %v", typedReasonsOf(list.Items))
			}
			if !strings.Contains(e.Message, "threshold 75") || !strings.Contains(e.Message, "quotaMode Enforce") {
				return false, "message: " + e.Message
			}
			return true, ""
		})

	// --- 5. NoSchedule means a new pod pends behind OUR taint. -------
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx, sizedClaim(namespace, "c", storageClassName, 1), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).Create(ctx, writerPod(namespace, "pending", "c", []string{"sleep", "3600"}, false), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Measured against k3s v1.36.4 on this VM: its
	// kube-scheduler's FailedScheduling message is the generic "1
	// node(s) had untolerated taint(s)" -- it does not name the taint's
	// key or value, though older scheduler versions are believed to have named it.
	// On a single-node cluster whose only
	// taint is ours, "untolerated taint" is exactly as specific a signal
	// as the literal key would be, so the check accepts either form
	// rather than asserting a message shape this cluster does not
	// produce -- but that equivalence only holds while our taint really
	// is the only one, so it is asserted immediately below rather than
	// assumed: a kubelet can apply node.kubernetes.io/not-ready or
	// disk-pressure on its own, and either would make the generic
	// message non-discriminating.
	if node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{}); err != nil {
		t.Fatalf("getting node %s: %v", nodeName, err)
	} else if len(node.Spec.Taints) != 1 || node.Spec.Taints[0].Key != outOfSpaceTaint {
		t.Fatalf("the generic FailedScheduling message below cannot be attributed to our taint while another stands: %v", node.Spec.Taints)
	}
	eventually(t, 2*time.Minute, "FailedScheduling naming an untolerated taint on the pending pod",
		func(ctx context.Context) (bool, string, error) {
			list, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.name=pending"})
			if err != nil {
				return false, "", err
			}
			for _, e := range list.Items {
				if e.Reason == "FailedScheduling" &&
					(strings.Contains(e.Message, outOfSpaceTaint) || strings.Contains(e.Message, "untolerated taint")) {
					return true, "", nil
				}
			}
			return false, fmt.Sprintf("saw %v", typedReasonsOf(list.Items)), nil
		})
	consistently(t, 20*time.Second, "the pending pod to stay Pending",
		func(ctx context.Context) (bool, string, error) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, "pending", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			return pod.Status.Phase == corev1.PodPending, string(pod.Status.Phase), nil
		})
	if err := clientset.CoreV1().Pods(namespace).Delete(ctx, "pending", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, "c", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	// --- 6. NoExecute: the writers are DELETED, not left Evicted. -----
	// An open question, measured on this cluster.
	if err := setPoolExhaustion(e2ePoolName, v1alpha1.OutOfSpaceNoExecute, fillDwellSecs); err != nil {
		t.Fatal(err)
	}
	eventually(t, 2*time.Minute, "the taint's effect to change to NoExecute in place",
		func(ctx context.Context) (bool, string, error) {
			node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			taint := ourTaintOn(node)
			if taint == nil || taint.Effect != corev1.TaintEffectNoExecute {
				return false, fmt.Sprintf("taint=%+v", taint), nil
			}
			if taint.TimeAdded == nil || !taint.TimeAdded.Time.Equal(taintedAt) {
				return false, fmt.Sprintf("timeAdded moved from %v to %v on an effect change", taintedAt, taint.TimeAdded), nil
			}
			return true, "", nil
		})
	for _, name := range []string{"writer-a", "writer-b"} {
		eventually(t, 2*time.Minute, name+" to be DELETED by the taint manager (no pod object, Evicted or otherwise)",
			func(ctx context.Context) (bool, string, error) {
				pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return true, "", nil
				}
				if err != nil {
					return false, "", err
				}
				return false, fmt.Sprintf("phase=%s reason=%s deletionTimestamp=%v", pod.Status.Phase, pod.Status.Reason, pod.DeletionTimestamp), nil
			})
		pollUntil(t, 30*time.Second, "a TaintManagerEviction event naming "+name,
			func(ctx context.Context) (bool, string) {
				list, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.name=" + name})
				if err != nil {
					return false, err.Error()
				}
				for _, e := range list.Items {
					if e.Reason == "TaintManagerEviction" {
						return true, ""
					}
				}
				return false, fmt.Sprintf("saw %v", typedReasonsOf(list.Items))
			})
	}

	// --- 7. The trap: a Succeeded pod holds the claim's deletion. -----
	if _, err := clientset.CoreV1().Pods(namespace).Create(ctx, writerPod(namespace, "done", "a", []string{"sh", "-c", "true"}, true), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Minute, "the trap pod to reach Succeeded on the tainted node (it tolerates the taint)",
		func(ctx context.Context) (bool, string, error) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, "done", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			if pod.Status.Phase == corev1.PodSucceeded {
				return true, "", nil
			}
			return false, podSummary(ctx, pod), nil
		})
	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, "a", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	consistently(t, 20*time.Second, "claim a to stay Terminating behind pvc-protection while the Succeeded pod references it",
		func(ctx context.Context) (bool, string, error) {
			pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "a", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			held := pvc.DeletionTimestamp != nil
			for _, f := range pvc.Finalizers {
				if f == "kubernetes.io/pvc-protection" {
					return held, "Terminating, pvc-protection held", nil
				}
			}
			return false, fmt.Sprintf("finalizers=%v deletionTimestamp=%v", pvc.Finalizers, pvc.DeletionTimestamp), nil
		})
	if err := clientset.CoreV1().Pods(namespace).Delete(ctx, "done", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, 2*time.Minute, "claim a to be deleted once the Succeeded pod is gone",
		func(ctx context.Context) (bool, string, error) {
			_, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "a", metav1.GetOptions{})
			return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
		})

	// --- 8. Recovery: space back, dwell, taint gone, Normal events. ---
	eventually(t, 3*time.Minute, "the pool to report over half free after A's data is released",
		func(ctx context.Context) (bool, string, error) {
			pool := poolStatusOf(t, ctx, nodeName, e2ePoolName)
			freePct := pool.FilesystemAvailBytes * 100 / pool.TotalBytes
			return freePct > 50, fmt.Sprintf("free=%d%%", freePct), nil
		})
	eventually(t, 3*time.Minute, "the taint to be removed after the dwell",
		func(ctx context.Context) (bool, string, error) {
			node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			return ourTaintOn(node) == nil, fmt.Sprintf("taint=%+v", ourTaintOn(node)), nil
		})
	pollUntil(t, 60*time.Second, "OutOfSpaceTaintRemoved and PoolUsageRecovered on the Node",
		func(ctx context.Context) (bool, string) {
			events, err := nodeEvents(ctx, nodeName)
			if err != nil {
				return false, err.Error()
			}
			if hasEvent(events, corev1.EventTypeNormal, evOutOfSpaceTaintRemoved) == nil || hasEvent(events, corev1.EventTypeNormal, evPoolUsageRecovered) == nil {
				return false, fmt.Sprintf("saw %v", typedReasonsOf(events))
			}
			return true, ""
		})
	eventually(t, 2*time.Minute, "CapacityCritical False",
		func(ctx context.Context) (bool, string, error) {
			var lvn v1alpha1.LocalVolumeNode
			if err := crClient.Get(ctx, types.NamespacedName{Name: nodeName}, &lvn); err != nil {
				return false, "", err
			}
			c := meta.FindStatusCondition(lvn.Status.Conditions, capacityCriticalType)
			return c != nil && c.Status == metav1.ConditionFalse, fmt.Sprintf("%+v", c), nil
		})
	eventually(t, 3*time.Minute, "every kube-system pod NoExecute displaced to be back (Running or Succeeded)",
		func(ctx context.Context) (bool, string, error) {
			pods, err := clientset.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, "", err
			}
			var notBack []string
			for _, p := range pods.Items {
				if p.Status.Phase != corev1.PodRunning && p.Status.Phase != corev1.PodSucceeded {
					notBack = append(notBack, p.Name+"="+string(p.Status.Phase))
				}
			}
			return len(notBack) == 0, fmt.Sprintf("%v (a system pod that never returns is a finding about the cluster's tolerations, not the driver)", notBack), nil
		})
}
