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
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// The carve-out fixture: a SECOND filesystem, mounted on the node after
// the node agent started, carrying two pools as sibling directories. The
// shared pool is the ROOT of its own filesystem, so no sibling pool can
// be added beside it -- which is why this scenario brings its own image
// instead of reusing the suite's.
//
// The arithmetic, derived rather than picked, so the next person can
// re-derive it instead of guessing which number is load-bearing. Every
// claim here is carveoutClaimBytes, and every volume takes the default
// overcommitPercent 100, at which the reservation EQUALS the request --
// that identity is what makes the two cap equalities exact rather than
// approximate, and it is why this scenario's StorageClasses carry no
// overcommit parameter:
//
//	carveoutGeneralCap  = 2 * carveoutClaimBytes  two claims fit EXACTLY, and a third is refused
//	                                              with allocatableBytes 0. Admission compares `<`,
//	                                              so a volume that exactly fits, fits -- the cap
//	                                              has to be a whole multiple of the claim or the
//	                                              refusal at step 5 would prove only rounding.
//	carveoutReservedCap = 1 * carveoutClaimBytes  one claim fits exactly: the carve-out itself.
//	3 * carveoutFillMiB = 1350 MiB                three fills of 450 MiB, each inside its own
//	                                              512 MiB quota (margin 62 MiB), so every fill
//	                                              must succeed and none of them proves a quota.
//	1350 + carveoutFillMarginMiB < availEmpty     the fills plus margin fit on the empty
//	                                              filesystem. ASSERTED at step 2 against the
//	                                              published filesystemAvailBytes, never assumed.
//	1536 + 512 > totalBytes (~1984 MiB)           step 7's overbooking, in numbers: three general
//	                                              volumes plus the reserved one, booked against a
//	                                              filesystem that cannot hold them.
//
// A 2 GiB mkfs.xfs image is UNMEASURED. The suite's measured geometry is
// 4 GiB (4032 MiB total, 3922 MiB available when empty) and 8 GiB (8128 /
// 7940): a near-constant ~64 MiB of overhead on total and ~110 to 190 MiB
// on available. Nothing below derives a byte count from the nominal 2 GiB
// -- totalBytes is pinned to the same 90% band requirePoolSize uses, and
// availEmpty is READ off the pool status and then asserted against.
//
// The project ID ranges (general 200000-209999, reserved 210000-219999)
// are disjoint from the shared pool's 100000-199999 and from each other.
// Ranges are per filesystem, so on a separate image they could not
// collide anyway -- they are disjoint because that is what the docs tell
// operators to do, and a fixture that contradicted the documentation
// would be the wrong example to point at.
const (
	carveoutImage         = "/var/lib/lv-e2e-carveout.img"
	carveoutMount         = "/var/lib/lv-e2e-carveout"
	carveoutImageGi       = 2
	carveoutGeneralPool   = "lv-e2e-general"
	carveoutReservedPool  = "lv-e2e-reserved"
	carveoutGeneralClass  = "lv-e2e-general"
	carveoutReservedClass = "lv-e2e-reserved"
	carveoutGeneralCap    = 1 * gibibyte   // 1024 MiB
	carveoutReservedCap   = 512 * mebibyte // 512 MiB
	carveoutClaimBytes    = 512 * mebibyte // every claim in this scenario
	carveoutFillMiB       = 450            // each of the three fills
	carveoutFillMarginMiB = 100
)

// claimOfBytes is sizedClaim in bytes rather than in whole Gi. Every
// claim in this scenario is 512 MiB, which sizedClaim cannot express;
// sizedClaim's own signature is left alone because other scenarios call
// it.
func claimOfBytes(namespace, name, class string, bytes int64) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &class,
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: *resource.NewQuantity(bytes, resource.BinarySI)}},
		},
	}
}

// poolIn is poolStatusOf without the t.Fatalf: it returns nil for a pool
// the agent has not published yet, which is exactly what step 2 spends
// five minutes waiting for. poolStatusOf is the fatal version, and is
// what every step after 2 uses, because by then the pool's absence is a
// failure rather than a state to wait through.
func poolIn(lvn *v1alpha1.LocalVolumeNode, pool string) *v1alpha1.PoolStatus {
	for i := range lvn.Status.Pools {
		if lvn.Status.Pools[i].Name == pool {
			return &lvn.Status.Pools[i]
		}
	}
	return nil
}

// poolNamesIn lists what the agent HAS published, for the message a
// missing pool produces.
func poolNamesIn(lvn *v1alpha1.LocalVolumeNode) []string {
	out := make([]string, 0, len(lvn.Status.Pools))
	for i := range lvn.Status.Pools {
		out = append(out, lvn.Status.Pools[i].Name)
	}
	return out
}

// setPoolCapacityBytes patches ONLY spec.capacityBytes and reads it back,
// in setPoolExhaustion's shape and for its reason: a patch the apiserver
// pruned -- because the served CRD predates the field -- fails with no
// error to the writer, and the negative control at step 7 would then
// "prove" the cap was removed while it was still in force. capacityBytes
// has existed since the first release, so this is belt and braces rather
// than a live risk.
func setPoolCapacityBytes(name string, bytes int64) error {
	ctx := context.Background()
	patch := fmt.Sprintf(`{"spec":{"capacityBytes":%d}}`, bytes)
	pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := crClient.Patch(ctx, pool, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		return fmt.Errorf("patching: %w", err)
	}
	var observed v1alpha1.LocalVolumePool
	if err := crClient.Get(ctx, types.NamespacedName{Name: name}, &observed); err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	if observed.Spec.CapacityBytes != bytes {
		return fmt.Errorf("the patch did not stick: capacityBytes is %d, want %d -- "+
			"a cluster serving a CRD without the field PRUNES the patch silently (make e2e-deploy)",
			observed.Spec.CapacityBytes, bytes)
	}
	return nil
}

// capacityForClass reports how many CSIStorageCapacity objects
// external-provisioner publishes for one StorageClass, and the capacity
// the last of them carries.
//
// The count is an assertion in its own right, not a loop guard: one node
// is one topology segment is exactly one object per class, so two would
// mean a stale object from an earlier run -- a stale object THAT CARRIES A
// CAPACITY -- is still steering the scheduler. One with a nil capacity is
// skipped below before it is ever counted, so the count says nothing about
// it; the paragraph after this one is why that skip is wanted anyway.
//
// An object whose Capacity POINTER is nil counts as absent rather than as
// zero. Step 4 asserts the general class reaches capacity 0, and folding
// nil into 0 would let an object that reports no capacity at all satisfy
// the very assertion that is supposed to prove the scheduler was told the
// pool is full.
func capacityForClass(ctx context.Context, class string) (found int, capacity int64, err error) {
	list, err := clientset.StorageV1().CSIStorageCapacities(driverNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, 0, err
	}
	for i := range list.Items {
		if list.Items[i].StorageClassName != class || list.Items[i].Capacity == nil {
			continue
		}
		found++
		capacity = list.Items[i].Capacity.Value()
	}
	return found, capacity, nil
}

// capacitySummary is capacityForClass's diagnostic: every
// CSIStorageCapacity in the driver's namespace, by class and capacity,
// with a nil capacity printed as such. It re-lists rather than
// complicating capacityForClass's return, because it is built only when
// an assertion has not held yet.
func capacitySummary(ctx context.Context) string {
	list, err := clientset.StorageV1().CSIStorageCapacities(driverNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Sprintf("(listing CSIStorageCapacity in %s: %v)", driverNamespace, err)
	}
	if len(list.Items) == 0 {
		return "(no CSIStorageCapacity objects at all -- is --enable-capacity set on external-provisioner?)"
	}
	out := make([]string, 0, len(list.Items))
	for i := range list.Items {
		capacity := "<nil>"
		if list.Items[i].Capacity != nil {
			capacity = fmt.Sprintf("%d", list.Items[i].Capacity.Value())
		}
		out = append(out, fmt.Sprintf("%s=%s", list.Items[i].StorageClassName, capacity))
	}
	return strings.Join(out, " ")
}

// TestACappedPoolKeepsASiblingPoolsCapacityWhileItIsFull is the driver's
// one documented answer to "keep 512 MiB free on this node so the
// reserved service can be recreated there": two pools as sibling
// directories on ONE filesystem, each with an explicit capacityBytes, one
// StorageClass each. Nothing else in this suite exercises two pools on
// one filesystem.
//
// Three things are proved, and the FIRST is the headline:
//
//   - the caps hold. General's third claim is refused (step 5) while its
//     sibling on the same disk still admits its own claim (step 6) and
//     still has its bytes PHYSICALLY free (step 8, which is what
//     separates "booked" from "there"). "Refused" at step 5 means the
//     SCHEDULER never placed the pod, because the general class's
//     CSIStorageCapacity read zero -- the controller's admit path is not
//     what step 5 exercises, and CreateVolume is never reached. Both read
//     the same published allocatableBytes, and that number is what this
//     scenario pins.
//   - the gap is real. With general's cap removed, the refused claim
//     admits and the two pools together book more than the filesystem
//     holds (step 7): an uncapped pool derives its limit from the whole
//     filesystem and knows nothing of its sibling's bookings.
//   - as a side effect: the node agent sees a filesystem mounted AFTER it
//     started, because it mounts / at /host with mountPropagation
//     HostToContainer and resolves every pool path under it
//     (--host-root). A Ready condition of PoolPathMissing or NotXFS at
//     step 2 is a finding about the DaemonSet, not about this test.
func TestACappedPoolKeepsASiblingPoolsCapacityWhileItIsFull(t *testing.T) {
	// The fill materialises the sparse image for real.
	requireHostFree(t, 2*carveoutImageGi<<30)
	ctx := context.Background()

	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) != 1 {
		t.Fatalf("this scenario needs exactly one node (the node rollup at step 2 and the single "+
			"CSIStorageCapacity object per class at step 3 are both statements about one node); got %d, err %v",
			len(nodes.Items), err)
	}
	nodeName := nodes.Items[0].Name

	generalPath := carveoutMount + "/general"
	reservedPath := carveoutMount + "/reserved"

	// A leftover pool from an aborted run is NOT auto-deleted: a pool
	// names a directory that may hold someone's data, and deleting it
	// here would make an aborted run destructive.
	for _, name := range []string{carveoutGeneralPool, carveoutReservedPool} {
		var existing v1alpha1.LocalVolumePool
		switch err := crClient.Get(ctx, types.NamespacedName{Name: name}, &existing); {
		case err == nil:
			t.Fatalf("LocalVolumePool %q already exists, at path %q -- this scenario creates it, and "+
				"refuses to delete a pool it did not make.\n"+
				"To clear a leftover from an aborted run: delete the PersistentVolumeClaims whose volumes "+
				"reference it, then `kubectl delete localvolumepool %s`, then on the node "+
				"`umount %s && rm -f %s`.",
				name, existing.Spec.Path, name, carveoutMount, carveoutImage)
		case !apierrors.IsNotFound(err):
			t.Fatalf("checking whether LocalVolumePool %q already exists: %v", name, err)
		}
	}

	// --- cleanups, registered in REVERSE order of execution ----------
	// (LIFO). The namespace's foreground delete is registered LAST so it
	// runs FIRST, because every cleanup registered above it depends on
	// the volumes being gone: the pool webhook refuses a delete while any
	// LocalVolume still names the pool, and the filesystem cannot be
	// unmounted while a volume directory on it is still mounted into a
	// pod. The unmount is registered FIRST and therefore runs LAST.
	t.Cleanup(func() {
		// Registered first, runs last: the scratch filesystem outlives
		// every object that was on it.
		teardown := strings.Join([]string{
			fmt.Sprintf("if mountpoint -q %[1]s; then umount %[1]s || umount -l %[1]s; fi",
				shellQuote(carveoutMount)),
			"rm -f " + shellQuote(carveoutImage),
			"rmdir " + shellQuote(carveoutMount) + " 2>/dev/null || true",
		}, "; ")
		if out, err := runOnNode(teardown); err != nil {
			t.Errorf("unmounting and removing the scratch filesystem on node %s: %v\nstdout: %s\n"+
				"A left-behind mount or image fails the NEXT run's precondition; clear it with "+
				"`umount %s; rm -f %s`.", e2eVM, err, out, carveoutMount, carveoutImage)
		}
	})
	t.Cleanup(func() {
		// The webhook refuses the delete while a LocalVolume still names
		// the pool, so the first attempts can legitimately be REFUSED
		// rather than failing -- the observed string carries the
		// refusal, which names the volumes still holding it.
		for _, name := range []string{carveoutGeneralPool, carveoutReservedPool} {
			pollUntil(t, 3*time.Minute, "LocalVolumePool "+name+" to accept its delete",
				func(ctx context.Context) (bool, string) {
					pool := &v1alpha1.LocalVolumePool{ObjectMeta: metav1.ObjectMeta{Name: name}}
					err := crClient.Delete(ctx, pool)
					if err == nil || apierrors.IsNotFound(err) {
						return true, ""
					}
					return false, err.Error()
				})
		}
	})
	t.Cleanup(func() {
		for _, class := range []string{carveoutGeneralClass, carveoutReservedClass} {
			err := clientset.StorageV1().StorageClasses().Delete(context.Background(), class, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("deleting StorageClass %s: %v", class, err)
			}
		}
	})
	t.Cleanup(func() {
		pollUntil(t, 5*time.Minute, "every LocalVolume in the scratch pools to be gone",
			func(ctx context.Context) (bool, string) {
				// A full List with an in-memory filter: this repository
				// declares no custom field selectors on its CRDs.
				var volumes v1alpha1.LocalVolumeList
				if err := crClient.List(ctx, &volumes); err != nil {
					return false, err.Error()
				}
				var left []string
				for i := range volumes.Items {
					switch volumes.Items[i].Spec.PoolName {
					case carveoutGeneralPool, carveoutReservedPool:
						left = append(left, volumes.Items[i].Name+" in "+volumes.Items[i].Spec.PoolName)
					}
				}
				return len(left) == 0, fmt.Sprintf("still assigned: %v", left)
			})
	})
	// Not newNamespace: its cleanup would be registered before these
	// four and would therefore run after them, which is the wrong end of
	// the LIFO order for every one of them.
	ns, err := clientset.CoreV1().Namespaces().Create(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "lv-e2e-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating a namespace: %v", err)
	}
	namespace := ns.Name
	t.Cleanup(func() {
		// Foreground: the PVCs must actually be deleted, not merely
		// marked, so DeleteVolume runs and the directories go away
		// before the cleanups below this one look for them.
		policy := metav1.DeletePropagationForeground
		if err := clientset.CoreV1().Namespaces().Delete(context.Background(), namespace,
			metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil {
			t.Logf("deleting namespace %s: %v", namespace, err)
		}
	})

	// --- 0. The scratch filesystem. ----------------------------------
	// The POOL ROOTS are the two subdirectories, not the mount point:
	// that is the layout the docs recommend, and the only layout in
	// which two pools can be siblings on one filesystem. The mount
	// point's own mode is irrelevant to the agent, which checks the pool
	// path -- hence 0700 root:root on the subdirectories and no chmod of
	// the mount point.
	//
	// The leftover handling at the top makes the fixture idempotent
	// against a run that died before its teardown.
	fixture := strings.Join([]string{
		"set -eu",
		fmt.Sprintf("if mountpoint -q %[1]s; then umount %[1]s || umount -l %[1]s; fi",
			shellQuote(carveoutMount)),
		"rm -f " + shellQuote(carveoutImage),
		"mkdir -p " + shellQuote(carveoutMount),
		fmt.Sprintf("truncate -s %dG %s", carveoutImageGi, shellQuote(carveoutImage)),
		"mkfs.xfs -q " + shellQuote(carveoutImage),
		fmt.Sprintf("mount -o loop,prjquota %s %s", shellQuote(carveoutImage), shellQuote(carveoutMount)),
		fmt.Sprintf("mkdir -m 0700 %s %s", shellQuote(generalPath), shellQuote(reservedPath)),
		fmt.Sprintf("chown root:root %s %s", shellQuote(generalPath), shellQuote(reservedPath)),
		// Mounting with -o prjquota can succeed on a kernel that
		// silently ignores it, so prove accounting is really on before
		// anything depends on it.
		fmt.Sprintf("xfs_quota -x -c 'state -p' %s | grep -q 'Accounting: ON'", shellQuote(carveoutMount)),
		// ENFORCEMENT as well, and not as a formality: a mount that came
		// up pqnoenforce accounts usage without capping it, so every
		// quota here would be advisory and step 8's premise -- each
		// volume held inside its own limit -- would be silently false
		// instead of failing.
		fmt.Sprintf("xfs_quota -x -c 'state -p' %s | grep -q 'Enforcement: ON'", shellQuote(carveoutMount)),
	}, "; ")
	if out, err := runOnNode(fixture); err != nil {
		t.Fatalf("building the scratch filesystem on node %s: %v\nstdout: %s\n"+
			"xfsprogs and a kernel that honours `mount -o loop,prjquota` are preconditions of this "+
			"whole suite (hack/lima-k3s.yaml and .github/workflows/e2e.yml assert both for the shared pool).",
			e2eVM, err, out)
	}

	// --- 1. Two pools on that filesystem, one StorageClass each. -----
	for _, p := range []struct {
		name, path     string
		capacity       int64
		idStart, idEnd uint32
	}{
		{carveoutGeneralPool, generalPath, carveoutGeneralCap, 200000, 209999},
		{carveoutReservedPool, reservedPath, carveoutReservedCap, 210000, 219999},
	} {
		if err := crClient.Create(ctx, &v1alpha1.LocalVolumePool{
			ObjectMeta: metav1.ObjectMeta{Name: p.name},
			Spec: v1alpha1.LocalVolumePoolSpec{
				Path:          p.path,
				CapacityBytes: p.capacity,
				// NodeSelector left nil: one node, and the nesting
				// webhook's selector-overlap check is not what this
				// scenario is about. Sibling directories do not nest, so
				// both creates are expected to be admitted.
				ProjectIDRange: v1alpha1.ProjectIDRange{Start: p.idStart, End: p.idEnd},
			},
		}); err != nil {
			t.Fatalf("creating LocalVolumePool %s at %s: %v", p.name, p.path, err)
		}
	}
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingWaitForFirstConsumer
	expansion := true
	for _, c := range []struct{ class, pool string }{
		{carveoutGeneralClass, carveoutGeneralPool},
		{carveoutReservedClass, carveoutReservedPool},
	} {
		// No overcommitPercent parameter: at the default 100 the
		// reservation equals the request, which is what makes every
		// equality in this scenario exact.
		if _, err := clientset.StorageV1().StorageClasses().Create(ctx, &storagev1.StorageClass{
			ObjectMeta:           metav1.ObjectMeta{Name: c.class},
			Provisioner:          driverName,
			ReclaimPolicy:        &reclaim,
			VolumeBindingMode:    &binding,
			AllowVolumeExpansion: &expansion,
			Parameters:           map[string]string{"pool": c.pool},
		}, metav1.CreateOptions{}); err != nil {
			// An existing class is NOT adopted, and the remedy is named
			// rather than taken: a leftover from a run that died before
			// its cleanup can carry different parameters -- another
			// pool, or an overcommitPercent -- and every equality in
			// this scenario is exact only while these are the
			// parameters. Deleting it is one command, and a StorageClass
			// holds no data.
			t.Fatalf("creating StorageClass %s for pool %s: %v\n"+
				"If that is AlreadyExists, clear the leftover with "+
				"`kubectl delete storageclass %s` and re-run.",
				c.class, c.pool, err, c.class)
		}
	}

	// --- 2. The agent sees the filesystem it was not started with. ---
	var availEmpty int64
	eventually(t, 5*time.Minute,
		"the node agent to publish both scratch pools on ONE new filesystem, each capped and fully allocatable",
		func(ctx context.Context) (bool, string, error) {
			var lvn v1alpha1.LocalVolumeNode
			if err := crClient.Get(ctx, types.NamespacedName{Name: nodeName}, &lvn); err != nil {
				return false, "", err
			}
			// The reason and message are in the observed string because
			// they are the finding: PoolPathMissing or NotXFS here means
			// the DaemonSet's HostToContainer propagation never
			// delivered the mount into the agent's namespace, which is a
			// fault in the chart, not in this scenario.
			ready := meta.FindStatusCondition(lvn.Status.Conditions, "Ready")
			if ready == nil {
				return false, fmt.Sprintf("no Ready condition yet; pools=%v", poolNamesIn(&lvn)), nil
			}
			if ready.Status != metav1.ConditionTrue {
				return false, fmt.Sprintf("Ready=%s reason=%s message=%q",
					ready.Status, ready.Reason, ready.Message), nil
			}

			general := poolIn(&lvn, carveoutGeneralPool)
			reserved := poolIn(&lvn, carveoutReservedPool)
			shared := poolIn(&lvn, e2ePoolName)
			if general == nil || reserved == nil || shared == nil {
				return false, fmt.Sprintf("pools published: %v", poolNamesIn(&lvn)), nil
			}

			// ONE filesystem, and a DIFFERENT one from the shared pool's
			// -- the whole point of the layout, and what the node rollup
			// below depends on.
			if general.FilesystemID == "" || general.FilesystemID != reserved.FilesystemID ||
				general.FilesystemID == shared.FilesystemID {
				return false, fmt.Sprintf("filesystemIDs: general=%q reserved=%q shared=%q",
					general.FilesystemID, reserved.FilesystemID, shared.FilesystemID), nil
			}

			for _, want := range []struct {
				pool     *v1alpha1.PoolStatus
				capacity int64
			}{{general, carveoutGeneralCap}, {reserved, carveoutReservedCap}} {
				// allocatableBytes is min(filesystemAvailBytes,
				// poolLimitBytes - reservedBytes - allocatedBytes), and
				// on an empty filesystem with more free than either cap
				// the min picks the POOL's headroom. That the two are
				// equal here is the cap being in force.
				if want.pool.PoolLimitBytes != want.capacity || want.pool.AllocatableBytes != want.capacity {
					return false, fmt.Sprintf("pool %s: poolLimitBytes=%d allocatableBytes=%d, want both %d",
						want.pool.Name, want.pool.PoolLimitBytes, want.pool.AllocatableBytes, want.capacity), nil
				}
				// requirePoolSize's band and its reasoning: mkfs.xfs
				// spends a variable slice of the image on the log and on
				// allocation-group metadata, so the floor is loose; the
				// ceiling has no slack because totalBytes may never
				// exceed the configured size.
				configured := int64(carveoutImageGi) * gibibyte
				if want.pool.TotalBytes > configured || want.pool.TotalBytes < configured-configured/10 {
					return false, fmt.Sprintf("pool %s: totalBytes=%d (%d MiB), outside the band [%d, %d] for a %d GiB image",
						want.pool.Name, want.pool.TotalBytes, want.pool.TotalBytes>>20,
						configured-configured/10, configured, carveoutImageGi), nil
				}
			}

			// The scratch filesystem counted ONCE, not once per pool:
			// the node rollup deduplicates by filesystemID, and a
			// rollup that double-counted it would advertise capacity
			// that does not exist.
			if wantRollup := shared.TotalBytes + general.TotalBytes; lvn.Status.CapacityBytes != wantRollup {
				return false, fmt.Sprintf("node capacityBytes=%d, want %d (shared %d + the scratch filesystem %d, counted once)",
					lvn.Status.CapacityBytes, wantRollup, shared.TotalBytes, general.TotalBytes), nil
			}

			availEmpty = general.FilesystemAvailBytes
			return true, "", nil
		})
	// Outside the wait, because it is not something to wait FOR: the
	// three fills have to fit on this filesystem, and that is a property
	// of the image, not of the reconciler.
	if need := int64(3*carveoutFillMiB+carveoutFillMarginMiB) * mebibyte; availEmpty < need {
		t.Fatalf("the empty scratch filesystem reports filesystemAvailBytes=%d (%d MiB), below the "+
			"%d MiB the three %d MiB fills plus a %d MiB margin need.\n"+
			"Either the image is smaller than the %d GiB this fixture creates, or mkfs.xfs overhead has "+
			"grown past the ~110 to 190 MiB measured on 4 and 8 GiB images -- re-derive the fill "+
			"arithmetic above rather than lowering the margin.",
			availEmpty, availEmpty>>20, need>>20, carveoutFillMiB, carveoutFillMarginMiB, carveoutImageGi)
	}

	// --- 3. The scheduler is told about the caps. --------------------
	// The CSIDriver sets storageCapacity: true, so these objects are
	// what the scheduler consults before it places a pod whose claim is
	// WaitForFirstConsumer. external-provisioner polls GetCapacity about
	// every 60 s and the agent republishes every resync (10 s in this
	// suite, test/e2e/values.yaml), so the two cadences stack -- hence
	// five minutes, not two.
	eventually(t, 5*time.Minute,
		"external-provisioner to publish exactly one CSIStorageCapacity per class, at that pool's cap",
		func(ctx context.Context) (bool, string, error) {
			for _, want := range []struct {
				class    string
				capacity int64
			}{
				{carveoutGeneralClass, carveoutGeneralCap},
				{carveoutReservedClass, carveoutReservedCap},
			} {
				found, capacity, err := capacityForClass(ctx, want.class)
				if err != nil {
					return false, "", err
				}
				if found != 1 || capacity != want.capacity {
					return false, fmt.Sprintf("class %s: %d object(s) carrying a capacity, last capacity %d; want exactly 1 at %d. All objects: %s",
						want.class, found, capacity, want.capacity, capacitySummary(ctx)), nil
				}
			}
			return true, "", nil
		})

	// --- 4. General's bookings fill its cap exactly. -----------------
	for _, suffix := range []string{"a", "b"} {
		claimName := "general-" + suffix
		if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx,
			claimOfBytes(namespace, claimName, carveoutGeneralClass, carveoutClaimBytes),
			metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating claim %s: %v", claimName, err)
		}
		if _, err := clientset.CoreV1().Pods(namespace).Create(ctx,
			writerPod(namespace, "writer-"+claimName, claimName, []string{"sleep", "3600"}, false),
			metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating writer-%s: %v", claimName, err)
		}
	}
	waitForRunning(t, namespace, "writer-general-a")
	waitForRunning(t, namespace, "writer-general-b")
	// BOTH layers must say "full" before step 5 runs. The controller's
	// admission check and the scheduler's capacity view are refreshed on
	// separate cadences, and a third claim created while either still
	// reports headroom can slip through the staleness window the limits
	// page documents -- which would make step 5 flake rather than fail.
	eventually(t, 5*time.Minute,
		"the general pool to be fully booked in its own status AND in the capacity the scheduler reads, with the reserved pool untouched",
		func(ctx context.Context) (bool, string, error) {
			general := poolStatusOf(t, ctx, nodeName, carveoutGeneralPool)
			reserved := poolStatusOf(t, ctx, nodeName, carveoutReservedPool)
			if general.AllocatedBytes != carveoutGeneralCap || general.AllocatableBytes != 0 || general.VolumeCount != 2 {
				return false, fmt.Sprintf("general: allocatedBytes=%d allocatableBytes=%d volumeCount=%d, want %d/0/2",
					general.AllocatedBytes, general.AllocatableBytes, general.VolumeCount, int64(carveoutGeneralCap)), nil
			}
			// The carve-out, stated as a number: general's two volumes
			// did not consume one byte of its sibling's allocatable.
			if reserved.AllocatedBytes != 0 || reserved.AllocatableBytes != carveoutReservedCap {
				return false, fmt.Sprintf("reserved: allocatedBytes=%d allocatableBytes=%d, want 0/%d",
					reserved.AllocatedBytes, reserved.AllocatableBytes, int64(carveoutReservedCap)), nil
			}
			found, capacity, err := capacityForClass(ctx, carveoutGeneralClass)
			if err != nil {
				return false, "", err
			}
			if found != 1 || capacity != 0 {
				return false, fmt.Sprintf("class %s: %d object(s) carrying a capacity, last capacity %d; want exactly 1 at 0. All objects: %s",
					carveoutGeneralClass, found, capacity, capacitySummary(ctx)), nil
			}
			return true, "", nil
		})

	// --- 5. A third general claim is refused. ------------------------
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx,
		claimOfBytes(namespace, "general-c", carveoutGeneralClass, carveoutClaimBytes),
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating claim general-c: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).Create(ctx,
		writerPod(namespace, "pending", "general-c", []string{"sleep", "3600"}, false),
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the pending pod: %v", err)
	}
	// The pod's events are in the observed string FOR THE RECORD only.
	// Nothing asserts on an event message here: this cluster's scheduler
	// wording for "no node has capacity for this claim" is unmeasured,
	// and the exhaustion scenario already records how generic k3s's
	// messages can be.
	consistently(t, 30*time.Second,
		"the third general claim and its pod to stay Pending while the pool's cap is fully booked",
		func(ctx context.Context) (bool, string, error) {
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, "pending", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "general-c", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			general := poolStatusOf(t, ctx, nodeName, carveoutGeneralPool)
			events, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
				FieldSelector: "involvedObject.name=pending"})
			if err != nil {
				return false, "", err
			}
			ok := pod.Status.Phase == corev1.PodPending &&
				pvc.Status.Phase == corev1.ClaimPending &&
				general.VolumeCount == 2
			return ok, fmt.Sprintf("pod=%s pvc=%s general volumeCount=%d; pod events %v",
				pod.Status.Phase, pvc.Status.Phase, general.VolumeCount, typedReasonsOf(events.Items)), nil
		})

	// --- 6. The reserved class still serves. THE HEADLINE. -----------
	if _, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Create(ctx,
		claimOfBytes(namespace, "reserved-a", carveoutReservedClass, carveoutClaimBytes),
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating claim reserved-a: %v", err)
	}
	if _, err := clientset.CoreV1().Pods(namespace).Create(ctx,
		writerPod(namespace, "writer-reserved", "reserved-a", []string{"sleep", "3600"}, false),
		metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating writer-reserved: %v", err)
	}
	waitForRunning(t, namespace, "writer-reserved")
	eventually(t, 3*time.Minute,
		"the reserved pool to serve its one claim while its sibling on the same filesystem is refusing claims -- THE GUARANTEE THIS WHOLE SCENARIO EXISTS FOR",
		func(ctx context.Context) (bool, string, error) {
			reserved := poolStatusOf(t, ctx, nodeName, carveoutReservedPool)
			ok := reserved.AllocatedBytes == carveoutReservedCap &&
				reserved.AllocatableBytes == 0 && reserved.VolumeCount == 1
			return ok, fmt.Sprintf("reserved: allocatedBytes=%d allocatableBytes=%d volumeCount=%d, want %d/0/1",
				reserved.AllocatedBytes, reserved.AllocatableBytes, reserved.VolumeCount, int64(carveoutReservedCap)), nil
		})

	// --- 7. Negative control: remove the cap, the refusal goes away. -
	// This runs BEFORE the fill on purpose. After 1350 MiB are on disk,
	// filesystemAvailBytes is below one claim and the min() in
	// allocatableBytes would pick the FILESYSTEM rather than the pool
	// headroom -- the claim would then be refused either way, and the
	// control could no longer tell "the cap did it" from "the disk did
	// it".
	if err := setPoolCapacityBytes(carveoutGeneralPool, 0); err != nil {
		t.Fatalf("removing the general pool's cap: %v", err)
	}
	eventually(t, 5*time.Minute,
		"the refused claim to admit once general is uncapped, OVERBOOKING the filesystem it shares with reserved",
		func(ctx context.Context) (bool, string, error) {
			pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "general-c", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, "pending", metav1.GetOptions{})
			if err != nil {
				return false, "", err
			}
			general := poolStatusOf(t, ctx, nodeName, carveoutGeneralPool)
			reserved := poolStatusOf(t, ctx, nodeName, carveoutReservedPool)
			// An uncapped pool derives its limit from the whole filesystem and knows
			// nothing of its sibling's bookings, so the two together
			// book more than the disk holds.
			booked := general.AllocatedBytes + reserved.AllocatedBytes
			ok := pvc.Status.Phase == corev1.ClaimBound &&
				pod.Status.Phase == corev1.PodRunning &&
				general.VolumeCount == 3 &&
				booked > general.TotalBytes
			return ok, fmt.Sprintf("pvc=%s pod=%s general volumeCount=%d; booked %d MiB (general %d + reserved %d) against a %d MiB filesystem",
				pvc.Status.Phase, pod.Status.Phase, general.VolumeCount,
				booked>>20, general.AllocatedBytes>>20, reserved.AllocatedBytes>>20, general.TotalBytes>>20), nil
		})
	if err := clientset.CoreV1().Pods(namespace).Delete(ctx, "pending", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting the pending pod: %v", err)
	}
	if err := clientset.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, "general-c", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting claim general-c: %v", err)
	}
	// The third volume must be GONE, not merely marked, before the cap
	// goes back on: a cap of 1024 MiB against 1536 MiB still booked
	// would leave the pool over its own limit for the rest of the test.
	eventually(t, 5*time.Minute, "the third general volume to be deleted so the pool is back to its two",
		func(ctx context.Context) (bool, string, error) {
			var volumes v1alpha1.LocalVolumeList
			if err := crClient.List(ctx, &volumes); err != nil {
				return false, "", err
			}
			var lingering []string
			for i := range volumes.Items {
				if c := volumes.Items[i].Spec.Claim; c != nil && c.Namespace == namespace && c.Name == "general-c" {
					lingering = append(lingering, volumes.Items[i].Name)
				}
			}
			general := poolStatusOf(t, ctx, nodeName, carveoutGeneralPool)
			return general.VolumeCount == 2 && len(lingering) == 0,
				fmt.Sprintf("general volumeCount=%d; volumes still claiming general-c: %v",
					general.VolumeCount, lingering), nil
		})
	// Put the cap back and read it back. No wait on status: step 8
	// asserts on the filesystem, not on the pool's headroom.
	if err := setPoolCapacityBytes(carveoutGeneralPool, carveoutGeneralCap); err != nil {
		t.Fatalf("restoring the general pool's cap: %v", err)
	}

	// --- 8. The space was physically there, not merely reserved. -----
	// Every volume is in Enforce with no overcommit, so capping general
	// is what left the reserved volume's 512 MiB actually free on the
	// shared filesystem. This step is what separates "booked" from
	// "there": without it, the whole scenario would be an assertion
	// about bookkeeping.
	for _, pod := range []string{"writer-general-a", "writer-general-b", "writer-reserved"} {
		if _, stderr, err := execInPod(t, namespace, pod, "dd", "if=/dev/zero", "of=/data/fill",
			"bs=1M", fmt.Sprintf("count=%d", carveoutFillMiB), "conv=fsync"); err != nil {
			t.Fatalf("%s's %d MiB write must succeed -- it is inside its own %d MiB quota, and the "+
				"three fills together were asserted to fit on this filesystem at step 2: %v\n"+
				"stderr: %s\ngeneral filesystemAvailBytes=%d",
				pod, carveoutFillMiB, carveoutClaimBytes>>20, err, stderr,
				poolStatusOf(t, ctx, nodeName, carveoutGeneralPool).FilesystemAvailBytes)
		}
	}
	eventually(t, 3*time.Minute,
		"the reserved volume's usage to publish and the filesystem to have really lost the three fills",
		func(ctx context.Context) (bool, string, error) {
			var volumes v1alpha1.LocalVolumeList
			if err := crClient.List(ctx, &volumes); err != nil {
				return false, "", err
			}
			var reservedUsed int64 = -1
			for i := range volumes.Items {
				if c := volumes.Items[i].Spec.Claim; c != nil && c.Namespace == namespace && c.Name == "reserved-a" {
					reservedUsed = volumes.Items[i].Status.UsedBytes
				}
			}
			general := poolStatusOf(t, ctx, nodeName, carveoutGeneralPool)
			// 50 MiB of slack on the filesystem figure, not on the
			// volume's: XFS metadata and the other pool's directory
			// entries move the filesystem number by a little, while the
			// project's own usedBytes is what dd wrote.
			wantAvail := availEmpty - int64(3*carveoutFillMiB-50)*mebibyte
			// A BAND, not a floor: a driver that reported the
			// filesystem's usage as the volume's would read all three
			// fills here -- 1350 MiB -- and has to fail this step.
			wantUsedLow := int64(carveoutFillMiB) * mebibyte
			wantUsedHigh := wantUsedLow + 32*mebibyte
			ok := reservedUsed >= wantUsedLow && reservedUsed <= wantUsedHigh &&
				general.FilesystemAvailBytes <= wantAvail
			return ok, fmt.Sprintf("reserved-a usedBytes=%d (want %d..%d); filesystemAvailBytes=%d (want <= %d, from %d empty)",
				reservedUsed, wantUsedLow, wantUsedHigh,
				general.FilesystemAvailBytes, wantAvail, availEmpty), nil
		})
}
