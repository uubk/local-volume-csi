// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	fs2 "io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

// envVolumeReconciler builds a reconciler against the envtest apiserver with both
// filesystem seams faked. fs is the interface rather than the concrete fake so a
// caller wanting a wrapper around it can still use this helper.
func envVolumeReconciler(t *testing.T, nodeName string, fs VolumeFilesystem, poolFS PoolFilesystem) *VolumeReconciler {
	t.Helper()
	dir := t.TempDir()
	return &VolumeReconciler{
		Client:    envClient,
		APIReader: envClient,
		Scheme:    envScheme,
		Recorder:  record.NewFakeRecorder(32),
		FS:        fs,
		PoolFS:    poolFS,
		Projection: &ProjectionSyncer{
			ProjectsPath: filepath.Join(dir, "projects"),
			ProjidPath:   filepath.Join(dir, "projid"),
		},
		NodeName:     nodeName,
		ResyncPeriod: time.Minute,
	}
}

// createVolume creates a LocalVolume and registers a cleanup that strips the
// finalizer BEFORE deleting; without the strip the cleanup wedges the shared
// apiserver for every later test, since only the release path removes it.
func createVolume(t *testing.T, volume *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	t.Helper()
	if err := envClient.Create(envtestCtx, volume); err != nil {
		t.Fatalf("creating %s: %v", volume.Name, err)
	}
	t.Cleanup(func() {
		var current v1alpha1.LocalVolume
		if err := envClient.Get(envtestCtx, client.ObjectKeyFromObject(volume), &current); err != nil {
			return
		}
		current.Finalizers = nil
		_ = envClient.Update(envtestCtx, &current)
		_ = envClient.Delete(envtestCtx, &current)
	})
	return volume
}

func newVolume(name, nodeID, poolName, path string, requestedBytes int64) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            nodeID,
			PoolName:          poolName,
			Path:              path,
			RequestedBytes:    requestedBytes,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
		},
	}
}

func reconcileVolume(t *testing.T, r *VolumeReconciler, name string) reconcile.Result {
	t.Helper()
	result, err := r.Reconcile(envtestCtx, reconcile.Request{
		NamespacedName: client.ObjectKey{Name: name},
	})
	if err != nil {
		t.Fatalf("Reconcile(%s): %v", name, err)
	}
	return result
}

func getVolume(t *testing.T, name string) v1alpha1.LocalVolume {
	t.Helper()
	var volume v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	return volume
}

// volumeReadyCondition reads the Ready condition off an already-fetched
// LocalVolume. Named distinctly from reconciler_test.go's readyCondition,
// which fetches a LocalVolumeNode by name — same concept, different
// object kind and calling convention.
func volumeReadyCondition(t *testing.T, volume v1alpha1.LocalVolume) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(volume.Status.Conditions, ConditionReady)
}

// Ownership is the VALUE of the pool's nodeIdentityKey, never the Kubernetes node
// name, so the fixture makes the two differ on purpose. A reconciler comparing
// spec.nodeID against r.NodeName would claim exactly the wrong volume.
func TestVolumeReconcilerClaimsByIdentityNotByNodeName(t *testing.T) {
	requireEnvtest(t)

	// A real temp directory, not a hardcoded path: if anyone later gives this
	// fakeFilesystem an Inspect result, provision would create the volume directory
	// on whatever real filesystem the pool path names.
	poolRoot := t.TempDir()

	createNode(t, "env-vol-owner-node", map[string]string{
		"topology.example.com/slot": "rack7-slot3",
		"pool":                      "env-vol-owner",
	})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "env-vol-owner-pool"},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            poolRoot,
			NodeSelector:    map[string]string{"pool": "env-vol-owner"},
			NodeIdentityKey: "topology.example.com/slot",
			ProjectIDRange:  v1alpha1.ProjectIDRange{Start: 7000, End: 7099},
		},
	})

	mine := createVolume(t, newVolume("pvc-env-owner-mine", "rack7-slot3",
		"env-vol-owner-pool", filepath.Join(poolRoot, "pvc-env-owner-mine"), 1<<30))
	notMine := createVolume(t, newVolume("pvc-env-owner-not", "env-vol-owner-node",
		"env-vol-owner-pool", filepath.Join(poolRoot, "pvc-env-owner-not"), 1<<30))

	r := envVolumeReconciler(t, "env-vol-owner-node", newFakeVolumeFilesystem(), &fakeFilesystem{})

	reconcileVolume(t, r, mine.Name)
	reconcileVolume(t, r, notMine.Name)

	if got := getVolume(t, mine.Name); len(got.Finalizers) == 0 {
		t.Fatalf("volume %s carries no finalizer; it matches this node's identity %q",
			mine.Name, "rack7-slot3")
	}
	if got := getVolume(t, notMine.Name); len(got.Finalizers) != 0 {
		t.Fatalf("volume %s carries finalizers %v; its nodeID is the node NAME, "+
			"which is not this node's identity", notMine.Name, got.Finalizers)
	}
}

// A volume naming a pool this node does not host is a recoverable
// configuration problem, not a failure: the pool may be created or
// relabelled at any moment.
func TestVolumeReconcilerReportsPoolNotFound(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-vol-nopool", map[string]string{
		"kubernetes.io/hostname": "env-vol-nopool",
	})

	volume := createVolume(t, newVolume("pvc-env-nopool", "env-vol-nopool",
		"a-pool-that-does-not-exist", "/mnt/nowhere/pvc-env-nopool", 1<<30))

	r := envVolumeReconciler(t, "env-vol-nopool", newFakeVolumeFilesystem(), &fakeFilesystem{})
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; a missing pool must be retried, not abandoned")
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhasePending {
		t.Fatalf("phase = %q, want %q", got.Status.Phase, v1alpha1.VolumePhasePending)
	}
	condition := volumeReadyCondition(t, got)
	if condition == nil {
		t.Fatal("no Ready condition; the fault has to be visible on the object")
	}
	if condition.Reason != ReasonPoolNotFound {
		t.Fatalf("reason = %q, want %q", condition.Reason, ReasonPoolNotFound)
	}
	if condition.Status != metav1.ConditionFalse {
		t.Fatalf("status = %q, want False", condition.Status)
	}
}

// Failed is terminal within the agent. Both routes
// into it are cases where retrying would overwrite another allocator's
// quota or present empty storage to a workload expecting its data.
func TestVolumeReconcilerLeavesFailedVolumesAlone(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-vol-failed", map[string]string{
		"kubernetes.io/hostname": "env-vol-failed",
		"pool":                   "env-vol-failed",
	})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "env-vol-failed-pool"},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:           "/mnt/env-vol-failed",
			NodeSelector:   map[string]string{"pool": "env-vol-failed"},
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 7100, End: 7199},
		},
	})

	volume := createVolume(t, newVolume("pvc-env-failed", "env-vol-failed",
		"env-vol-failed-pool", "/mnt/env-vol-failed/pvc-env-failed", 1<<30))
	volume.Status.Phase = v1alpha1.VolumePhaseFailed
	volume.Status.ProjectID = 7150
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Failed status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, "env-vol-failed", fs, &fakeFilesystem{})
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; Failed is terminal", result.RequeueAfter)
	}
	if len(fs.stamps) != 0 {
		t.Fatalf("the filesystem was touched (%v); a Failed volume is not reprovisioned", fs.stamps)
	}
	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want it to stay %q", got.Status.Phase, v1alpha1.VolumePhaseFailed)
	}
}

// provisionFixture builds a node, a pool rooted at a real temp directory, and a
// fake filesystem programmed for that path. Every fixture uses unique names and a
// unique projectIDRange, because envtest cases share one apiserver and LocalVolume
// is cluster-scoped.
func provisionFixture(t *testing.T, suffix string, rangeStart, rangeEnd uint32) (
	poolRoot, nodeName, poolName string, poolFS *fakeFilesystem,
) {
	t.Helper()

	poolRoot = t.TempDir()
	nodeName = "env-prov-" + suffix
	poolName = "env-prov-pool-" + suffix

	createNode(t, nodeName, map[string]string{
		"kubernetes.io/hostname": nodeName,
		"pool":                   poolName,
	})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:               poolRoot,
			NodeSelector:       map[string]string{"pool": poolName},
			ProjectIDRange:     v1alpha1.ProjectIDRange{Start: rangeStart, End: rangeEnd},
			MinInodesPerVolume: 8192,
		},
	})

	poolFS = &fakeFilesystem{results: map[string]fakeResult{
		poolRoot: {facts: PoolFacts{
			FilesystemID: 0x801,
			TotalBytes:   512 << 30,
			AvailBytes:   400 << 30,
			// 512 GiB with imaxpct=25 delivers 268435456 inodes, so the
			// derived ratio is 268435456 / 2 / 512 = 262144 — the
			// ceiling, and the value the derivation
			// reproduces on that tier.
			TotalInodes: 268435456,
			MaxInodes:   268435456,
			FreeInodes:  268000000,

			// The same value fakeVolumeFilesystem rounds to. These two
			// stand in for statfs and for the kernel respectively, so a
			// fixture where they disagree models a machine that does
			// not exist -- and provision's alreadyInForce compares one
			// against the other.
			BlockBytes: fakeBlockBytes,
		}},
	}}
	return poolRoot, nodeName, poolName, poolFS
}

func TestVolumeReconcilerProvisionsAVolume(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "happy", 7200, 7299)
	volumePath := filepath.Join(poolRoot, "pvc-env-prov-happy")

	// 8 GiB at 400% overcommit: reservation 2 GiB, bhard the full 8 GiB.
	// Inode rating: 262144 per GiB x 8 GiB = 2097152.
	volume := createVolume(t, newVolume("pvc-env-prov-happy", nodeName,
		poolName, volumePath, 8<<30))
	volume.Spec.OvercommitPercent = 400
	if err := envClient.Update(envtestCtx, volume); err != nil {
		t.Fatalf("setting overcommit: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; usage changes with no API event and needs the timer")
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
	if got.Status.ProjectID != 7200 {
		t.Fatalf("projectID = %d, want 7200 (the lowest free in 7200-7299)", got.Status.ProjectID)
	}
	if got.Status.ReservationBytes != 2<<30 {
		t.Fatalf("reservationBytes = %d, want %d", got.Status.ReservationBytes, int64(2<<30))
	}
	if got.Status.AppliedQuotaBytes != 8<<30 {
		t.Fatalf("appliedQuotaBytes = %d, want %d", got.Status.AppliedQuotaBytes, int64(8<<30))
	}
	if got.Status.InodeLimit != 2097152 {
		t.Fatalf("inodeLimit = %d, want 2097152 (262144/GiB x 8GiB)", got.Status.InodeLimit)
	}
	if got.Status.AppliedInodeLimit != 2097152 {
		t.Fatalf("appliedInodeLimit = %d, want 2097152 in Enforce mode", got.Status.AppliedInodeLimit)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Status != metav1.ConditionTrue || condition.Reason != ReasonProvisioned {
		t.Fatalf("Ready condition = %+v, want True/%s", condition, ReasonProvisioned)
	}

	if fs.stamps[volumePath] != 7200 {
		t.Fatalf("stamps[%s] = %d, want 7200", volumePath, fs.stamps[volumePath])
	}
	if limits := fs.limits[7200]; limits.BlockLimit != 8<<30 || limits.InodeLimit != 2097152 {
		t.Fatalf("limits[7200] = %+v, want BlockLimit %d InodeLimit 2097152",
			limits, uint64(8<<30))
	}

	info, err := os.Stat(volumePath)
	if err != nil {
		t.Fatalf("volume directory: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o777 {
		t.Fatalf("volume directory mode = %v, want %v", got, os.FileMode(0o777))
	}

	descriptor, err := volumefs.ReadDescriptor(poolRoot, volume.Name)
	if err != nil {
		t.Fatalf("descriptor: %v", err)
	}
	if descriptor.ProjectID != 7200 || descriptor.Phase != string(v1alpha1.VolumePhaseReady) {
		t.Fatalf("descriptor = %+v, want projectID 7200 and phase Ready", descriptor)
	}
	if descriptor.Claim != nil {
		t.Fatalf("descriptor.claim = %+v, want null until the controller supplies it", descriptor.Claim)
	}
}

// stampObserver wraps fakeVolumeFilesystem so Stamp can check what is DURABLE at
// the instant it is entered. A plain post-Reconcile assertion on projectID cannot
// exclude an implementation that assigns the ID in memory and defers every API
// write to the end of provision, since fault's own writeStatus persists it anyway.
type stampObserver struct {
	*fakeVolumeFilesystem
	t    *testing.T
	name string

	called             bool
	persistedIDAtStamp uint32
}

func (s *stampObserver) Stamp(dir string, projectID uint32) error {
	s.t.Helper()
	var persisted v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: s.name}, &persisted); err != nil {
		s.t.Fatalf("reading the persisted volume before Stamp: %v", err)
	}
	s.called = true
	s.persistedIDAtStamp = persisted.Status.ProjectID
	return s.fakeVolumeFilesystem.Stamp(dir, projectID)
}

// The ID is written to status BEFORE the filesystem is touched, because a crash
// between write and stamp is recoverable and the reverse is not. stampObserver is
// what makes this a real discriminator rather than a partial one.
func TestVolumeReconcilerCommitsTheProjectIDBeforeStamping(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "order", 7300, 7399)
	volume := createVolume(t, newVolume("pvc-env-prov-order", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-prov-order"), 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.stampErr = errors.New("injected: FS_IOC_FSSETXATTR failed")
	observer := &stampObserver{fakeVolumeFilesystem: fs, t: t, name: volume.Name}

	r := envVolumeReconciler(t, nodeName, observer, poolFS)
	reconcileVolume(t, r, volume.Name)

	if !observer.called {
		t.Fatal("Stamp was never called")
	}
	if observer.persistedIDAtStamp == 0 {
		t.Fatalf("projectID was not yet durably persisted when Stamp was entered "+
			"(persistedIDAtStamp = %d); an implementation that assigns the ID in "+
			"memory and defers every write until the end of provision would stamp "+
			"before anything durable exists — exactly the crash window the "+
			"write-before-stamp rule forbids", observer.persistedIDAtStamp)
	}

	got := getVolume(t, volume.Name)
	if got.Status.ProjectID != 7300 {
		t.Fatalf("projectID = %d, want 7300 persisted despite the stamp failing; "+
			"an ID committed only after a successful stamp is lost on every crash "+
			"in between, and the directory it stamped is then invisible to every "+
			"future allocation", got.Status.ProjectID)
	}
	if condition := volumeReadyCondition(t, got); condition == nil || condition.Reason != ReasonFilesystemError {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonFilesystemError)
	}
}

// A full range is recoverable, not terminal.
func TestVolumeReconcilerReportsRangeExhaustion(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "exhausted", 7400, 7400)

	// One volume already holds the range's only ID.
	holder := createVolume(t, newVolume("pvc-env-prov-holder", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-prov-holder"), 1<<30))
	holder.Status.ProjectID = 7400
	holder.Status.Phase = v1alpha1.VolumePhaseReady
	if err := envClient.Status().Update(envtestCtx, holder); err != nil {
		t.Fatalf("seeding the holder's project ID: %v", err)
	}

	volumePath := filepath.Join(poolRoot, "pvc-env-prov-nofree")
	volume := createVolume(t, newVolume("pvc-env-prov-nofree", nodeName, poolName, volumePath, 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; deleting another volume frees an ID, so this must retry")
	}
	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhasePending {
		t.Fatalf("phase = %q, want Pending — exhaustion is not terminal", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonProjectIDRangeExhausted {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonProjectIDRangeExhausted)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("a directory was created for a volume with no project ID: stat err = %v", err)
	}
}

// A range used up by directories no LocalVolume describes is reported as such:
// deleting volumes, the obvious reaction to exhaustion, would not help.
func TestVolumeReconcilerReportsARangeHeldByLeftoverDirectories(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "leftover-full", 21000, 21001)
	volume := createVolume(t, newVolume("pvc-env-leftover-full", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-leftover-full"), 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.limits[21000] = VolumeUsage{InodeCount: 1}
	fs.limits[21001] = VolumeUsage{BlockBytes: 1 << 20, InodeCount: 3}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	condition := volumeReadyCondition(t, getVolume(t, volume.Name))
	if condition == nil || condition.Reason != ReasonProjectIDRangeExhausted {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonProjectIDRangeExhausted)
	}
	if want := "2 held by files no LocalVolume on this node describes"; !strings.Contains(condition.Message, want) {
		t.Errorf("message = %q, want it to say %q", condition.Message, want)
	}

	// Removing one of the directories is enough.
	delete(fs.limits, 21001)
	reconcileVolume(t, r, volume.Name)
	if got := getVolume(t, volume.Name); got.Status.ProjectID != 21001 || got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Errorf("projectID = %d, phase = %q, want 21001 and Ready", got.Status.ProjectID, got.Status.Phase)
	}
}

// A pass that dies after committing the ID leaves a directory charged to it. The
// next pass must take that for this volume's own data.
func TestVolumeReconcilerKeepsItsIDWhenProvisioningIsInterrupted(t *testing.T) {
	requireEnvtest(t)

	for _, provenance := range []v1alpha1.Provenance{v1alpha1.ProvenanceNative, v1alpha1.ProvenanceAdopted} {
		t.Run(string(provenance), func(t *testing.T) {
			suffix := "interrupted-" + strings.ToLower(string(provenance))
			start := uint32(21100)
			if provenance == v1alpha1.ProvenanceAdopted {
				start = 21200
			}
			poolRoot, nodeName, poolName, poolFS := provisionFixture(t, suffix, start, start+99)
			path := filepath.Join(poolRoot, "pvc-"+suffix)
			volume := newVolume("pvc-"+suffix, nodeName, poolName, path, 1<<30)
			volume.Spec.Provenance = provenance
			if provenance == v1alpha1.ProvenanceAdopted {
				adoptedDir(t, path)
			}
			createVolume(t, volume)

			fs := newFakeVolumeFilesystem()
			fs.measureOnDisk = true
			fs.limitsErr = errors.New("injected: the pass stops after the stamp")
			// A leftover on the first ID, so that the volume's own ID is one
			// the scan had to move to.
			fs.limits[start] = VolumeUsage{}
			fs.stamps[adoptedDir(t, filepath.Join(poolRoot, "leftover"))] = start

			reconcileVolume(t, envVolumeReconciler(t, nodeName, fs, poolFS), volume.Name)
			if got := getVolume(t, volume.Name); got.Status.ProjectID != start+1 || fs.stamps[path] != start+1 {
				t.Fatalf("projectID = %d, stamp = %d, want both %d before the interruption means anything",
					got.Status.ProjectID, fs.stamps[path], start+1)
			}

			fs.limitsErr = nil
			reconcileVolume(t, envVolumeReconciler(t, nodeName, fs, poolFS), volume.Name)
			if got := getVolume(t, volume.Name); got.Status.ProjectID != start+1 || got.Status.Phase != v1alpha1.VolumePhaseReady {
				t.Fatalf("projectID = %d, phase = %q after the retry, want %d and Ready (condition %+v)",
					got.Status.ProjectID, got.Status.Phase, start+1, volumeReadyCondition(t, got))
			}
		})
	}
}

// Account mode clears the kernel limits and still publishes the rating.
// The fake is pre-seeded with non-zero limits so an
// implementation that simply skips ApplyLimits in Account mode fails.
func TestVolumeReconcilerAccountModeClearsTheKernelLimits(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "account", 7500, 7599)
	volume := createVolume(t, newVolume("pvc-env-prov-account", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-prov-account"), 4<<30))
	volume.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	if err := envClient.Update(envtestCtx, volume); err != nil {
		t.Fatalf("switching to Account mode: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	fs.limits[7500] = VolumeUsage{BlockLimit: 999, InodeLimit: 999}

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	if limits := fs.limits[7500]; limits.BlockLimit != 0 || limits.InodeLimit != 0 {
		t.Fatalf("limits[7500] = %+v, want both zero; a volume that reads Account "+
			"in its spec while the kernel still enforces is the inverse of the "+
			"failure this driver exists to eliminate", limits)
	}

	got := getVolume(t, volume.Name)
	if got.Status.AppliedInodeLimit != 0 {
		t.Fatalf("appliedInodeLimit = %d, want 0", got.Status.AppliedInodeLimit)
	}
	// 262144/GiB x 4 GiB.
	if got.Status.InodeLimit != 1048576 {
		t.Fatalf("inodeLimit = %d, want 1048576 — the rating is published in both modes",
			got.Status.InodeLimit)
	}
}

// A Ready volume whose directory vanished is data loss.
// The final assertion is the one that matters — an implementation that
// reports the fault and creates the directory anyway would satisfy every
// other check here.
func TestVolumeReconcilerFailsAReadyVolumeWithNoDirectory(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "datamissing", 7600, 7699)
	volumePath := filepath.Join(poolRoot, "pvc-env-prov-gone")

	volume := createVolume(t, newVolume("pvc-env-prov-gone", nodeName, poolName, volumePath, 1<<30))
	volume.Status.Phase = v1alpha1.VolumePhaseReady
	volume.Status.ProjectID = 7650
	volume.Status.AppliedMode = volumefs.ModeWorldWritable
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Ready status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; VolumeDataMissing is terminal", result.RequeueAfter)
	}
	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonVolumeDataMissing {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonVolumeDataMissing)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("the volume directory was recreated (stat err = %v); an empty volume "+
			"handed to a workload that expects its data is worse than failing to mount",
			err)
	}
}

// The label has to come off again, or the work list never drains.
func TestVolumeReconcilerMaintainsTheExceedsLabelInBothDirections(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "label", 7700, 7799)
	volume := createVolume(t, newVolume("pvc-env-prov-label", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-prov-label"), 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	// 47 GiB against a 1 GiB request — the adopted-volume case. Only once the
	// volume owns the ID: an ID with data on it is not handed out.
	fs.limits[7700] = VolumeUsage{BlockBytes: 47 << 30}
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if !got.Status.ExceedsRequest {
		t.Fatal("exceedsRequest is false for 47Gi used against a 1Gi request")
	}
	if got.Labels[LabelExceedsRequest] != "true" {
		t.Fatalf("labels = %v, want %s=true", got.Labels, LabelExceedsRequest)
	}

	// The operator grows the PVC; usage is now within the request.
	fs.limits[7700] = VolumeUsage{BlockBytes: 47 << 30, BlockLimit: 100 << 30}
	current := getVolume(t, volume.Name)
	current.Spec.RequestedBytes = 100 << 30
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatalf("growing the request: %v", err)
	}
	reconcileVolume(t, r, volume.Name)

	got = getVolume(t, volume.Name)
	if got.Status.ExceedsRequest {
		t.Fatal("exceedsRequest is still true after the request grew past usage")
	}
	if _, present := got.Labels[LabelExceedsRequest]; present {
		t.Fatalf("labels = %v, want %s removed; a work list that never drains "+
			"is not a work list", got.Labels, LabelExceedsRequest)
	}
}

// An unchanged descriptor is not rewritten. Seeding a
// distinctly old updatedAt makes this deterministic — comparing two live
// writes would not, because WriteDescriptor truncates to the second and
// two reconciles in the same second produce identical timestamps.
func TestVolumeReconcilerRewritesTheDescriptorOnlyWhenItChanges(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "descriptor", 7800, 7899)
	volume := createVolume(t, newVolume("pvc-env-prov-desc", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-prov-desc"), 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	stamp := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	seeded, err := volumefs.ReadDescriptor(poolRoot, volume.Name)
	if err != nil {
		t.Fatalf("reading the descriptor: %v", err)
	}
	seeded.UpdatedAt = stamp
	if err := volumefs.WriteDescriptor(poolRoot, *seeded); err != nil {
		t.Fatalf("seeding the timestamp: %v", err)
	}

	reconcileVolume(t, r, volume.Name)

	unchanged, err := volumefs.ReadDescriptor(poolRoot, volume.Name)
	if err != nil {
		t.Fatalf("reading the descriptor: %v", err)
	}
	if !unchanged.UpdatedAt.Equal(stamp) {
		t.Fatalf("updatedAt = %v, want it untouched at %v; nothing about the volume "+
			"changed", unchanged.UpdatedAt, stamp)
	}

	// And the guard must not over-suppress: a real change is written.
	current := getVolume(t, volume.Name)
	current.Spec.RequestedBytes = 2 << 30
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatalf("growing the request: %v", err)
	}
	reconcileVolume(t, r, volume.Name)

	rewritten, err := volumefs.ReadDescriptor(poolRoot, volume.Name)
	if err != nil {
		t.Fatalf("reading the descriptor: %v", err)
	}
	if rewritten.UpdatedAt.Equal(stamp) {
		t.Fatalf("updatedAt is still %v after requestedBytes changed; the guard "+
			"suppressed a write it should have made", stamp)
	}
	if rewritten.RequestedBytes != 2<<30 {
		t.Fatalf("descriptor requestedBytes = %d, want %d", rewritten.RequestedBytes, int64(2<<30))
	}
}

// The last two assertions are the load-bearing ones: an implementation that sets
// Failed and stamps anyway satisfies every other check, and that is exactly the
// silent overwrite this guard exists to prevent.
func TestVolumeReconcilerFailsOnAProjectIDCollision(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "collision", 7900, 7999)
	volumePath := filepath.Join(poolRoot, "pvc-env-collision")

	// Pre-existing, and not ours: that is what a collision means.
	if err := os.Mkdir(volumePath, 0o750); err != nil {
		t.Fatalf("seeding the other allocator's directory: %v", err)
	}
	if err := os.Chmod(volumePath, 0o750); err != nil {
		t.Fatalf("seeding the other allocator's mode: %v", err)
	}

	volume := createVolume(t, newVolume("pvc-env-collision", nodeName, poolName, volumePath, 1<<30))
	volume.Status.ProjectID = 7950
	volume.Status.Phase = v1alpha1.VolumePhasePending
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the allocated ID: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	// Another allocator got here first — containerd's overlay2 quotas and
	// kubelet's fsquota both hand out project IDs where enabled.
	fs.stamps[volumePath] = 4242

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; a collision is terminal", result.RequeueAfter)
	}
	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonProjectIDCollision {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonProjectIDCollision)
	}
	if fs.stamps[volumePath] != 4242 {
		t.Fatalf("stamps[%s] = %d, want it left at 4242; re-stamping silently "+
			"overwrites whatever else owns that project ID, which is the failure "+
			"a project ID collision causes", volumePath, fs.stamps[volumePath])
	}
	info, err := os.Stat(volumePath)
	if err != nil {
		t.Fatalf("the other allocator's directory is gone: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o750 {
		t.Fatalf("mode = %v, want %v left alone; the directory was widened to "+
			"world-writable before anything established whether it is ours, and "+
			"there is to be no silent overwrite", mode, os.FileMode(0o750))
	}
}

// Zero is what the kernel reports for a directory that was never stamped
// — a freshly created one, or a crash between mkdir and stamp. It is the
// resume path, not a collision, and an implementation that
// treated any disagreement as a collision would fail every first
// provision.
func TestVolumeReconcilerStampsAnUnstampedDirectory(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "unstamped", 8000, 8099)
	volumePath := filepath.Join(poolRoot, "pvc-env-unstamped")

	volume := createVolume(t, newVolume("pvc-env-unstamped", nodeName, poolName, volumePath, 1<<30))
	volume.Status.ProjectID = 8050
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the allocated ID: %v", err)
	}

	fs := newFakeVolumeFilesystem() // VerifyStamp reports 0 for an unknown path.
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
	if fs.stamps[volumePath] != 8050 {
		t.Fatalf("stamps[%s] = %d, want 8050", volumePath, fs.stamps[volumePath])
	}
}

// requireWarningEvent drains one event from the fake recorder and checks
// its type and reason. The FakeRecorder formats events as
// "<Type> <Reason> <Message>".
func requireWarningEvent(t *testing.T, r *VolumeReconciler, reason string) string {
	t.Helper()

	recorder, ok := r.Recorder.(*record.FakeRecorder)
	if !ok {
		t.Fatalf("Recorder is %T, want *record.FakeRecorder", r.Recorder)
	}
	select {
	case event := <-recorder.Events:
		want := "Warning " + reason + " "
		if !strings.HasPrefix(event, want) {
			t.Fatalf("event = %q, want it to start with %q", event, want)
		}
		return event
	default:
		t.Fatalf("no event was emitted; one is required, and a condition " +
			"alone is not visible in kubectl describe")
	}
	return ""
}

// Warning rather than Normal: this is data loss the admin
// chose by reassigning an identity to a clean node, and it must be
// reported, never papered over.
func TestVolumeReconcilerEmitsAWarningOnVolumeDataMissing(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "eventgone", 8100, 8199)
	volumePath := filepath.Join(poolRoot, "pvc-env-event-gone")

	volume := createVolume(t, newVolume("pvc-env-event-gone", nodeName, poolName, volumePath, 1<<30))
	volume.Status.Phase = v1alpha1.VolumePhaseReady
	volume.Status.ProjectID = 8150
	volume.Status.AppliedMode = volumefs.ModeWorldWritable
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Ready status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	event := requireWarningEvent(t, r, ReasonVolumeDataMissing)
	if !strings.Contains(event, volumePath) {
		t.Fatalf("event = %q, want it to name the missing path %q", event, volumePath)
	}
}

func TestVolumeReconcilerEmitsAWarningOnProjectIDCollision(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "eventcollision", 8200, 8299)
	volumePath := filepath.Join(poolRoot, "pvc-env-event-collision")

	volume := createVolume(t, newVolume("pvc-env-event-collision", nodeName, poolName, volumePath, 1<<30))
	volume.Status.ProjectID = 8250
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the allocated ID: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	fs.stamps[volumePath] = 4242

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	requireWarningEvent(t, r, ReasonProjectIDCollision)
}

// A recoverable fault gets a condition, not an event. Events are for the
// two terminal states; emitting one every resync for a pool that has not
// been created yet would bury the two that matter.
func TestVolumeReconcilerDoesNotEventOnRecoverableFaults(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-vol-noevent", map[string]string{
		"kubernetes.io/hostname": "env-vol-noevent",
	})
	volume := createVolume(t, newVolume("pvc-env-noevent", "env-vol-noevent",
		"a-pool-that-does-not-exist", "/mnt/nowhere/pvc-env-noevent", 1<<30))

	r := envVolumeReconciler(t, "env-vol-noevent", newFakeVolumeFilesystem(), &fakeFilesystem{})
	reconcileVolume(t, r, volume.Name)

	recorder := r.Recorder.(*record.FakeRecorder)
	select {
	case event := <-recorder.Events:
		t.Fatalf("a recoverable PoolNotFound emitted %q; events are for terminal "+
			"states, and one per resync would bury the two that matter", event)
	default:
	}
}

// deleteAndReconcile issues the delete and runs one reconcile pass.
func deleteAndReconcile(t *testing.T, r *VolumeReconciler, name string) reconcile.Result {
	t.Helper()
	var volume v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume); err != nil {
		t.Fatalf("reading %s before delete: %v", name, err)
	}
	if err := envClient.Delete(envtestCtx, &volume); err != nil {
		t.Fatalf("deleting %s: %v", name, err)
	}
	return reconcileVolume(t, r, name)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestVolumeReconcilerReleasesAVolume(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "release", 8300, 8399)
	volumePath := filepath.Join(poolRoot, "pvc-env-release")

	volume := createVolume(t, newVolume("pvc-env-release", nodeName, poolName, volumePath, 1<<30))
	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	if _, err := os.Stat(volumePath); err != nil {
		t.Fatalf("the volume was never provisioned, so releasing it proves nothing: %v", err)
	}

	deleteAndReconcile(t, r, volume.Name)

	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("volume directory survived the release: stat err = %v", err)
	}
	if _, err := volumefs.ReadDescriptor(poolRoot, volume.Name); !errors.Is(err, fs2.ErrNotExist) {
		t.Fatalf("descriptor survived the release: err = %v", err)
	}
	var gone v1alpha1.LocalVolume
	err := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &gone)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the object still exists with finalizers %v; err = %v", gone.Finalizers, err)
	}
	if limits := fs.limits[8300]; limits.BlockLimit != 0 || limits.InodeLimit != 0 {
		t.Fatalf("limits[8300] = %+v, want both cleared before the ID becomes reusable", limits)
	}
}

// legacyCleanupFixture builds a pool, a node, and a REAL legacy directory with
// content in it, then returns an uncreated LocalVolume marked spec.legacyCleanup.
func legacyCleanupFixture(t *testing.T, suffix string, rangeStart, rangeEnd uint32) (
	poolRoot, legacyPath string, volume *v1alpha1.LocalVolume, poolFS *fakeFilesystem,
) {
	t.Helper()

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, suffix, rangeStart, rangeEnd)
	legacyPath = filepath.Join(poolRoot, "pvc-legacy-"+suffix)

	if err := os.Mkdir(legacyPath, 0o750); err != nil {
		t.Fatalf("seeding the legacy directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyPath, "tenant-data.bin"),
		[]byte("legacy tenant data that must survive being ignored, and vanish on delete"),
		0o640); err != nil {
		t.Fatalf("seeding legacy content: %v", err)
	}

	volume = newVolume("pvc-legacy-"+suffix, nodeName, poolName, legacyPath, 1<<30)
	// Mirrors the controller's own cleanup record: Account rather than Enforce,
	// Native rather than Adopted. Defence in depth — if the branch under test were
	// bypassed, the worst case becomes a chmod rather than enforcement against live
	// legacy data or a stamping walk.
	volume.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	volume.Spec.LegacyCleanup = true

	return poolRoot, legacyPath, volume, poolFS
}

// TestALegacyCleanupRecordIsNeverProvisioned pins the one branch that keeps
// cleanup records inert. The wrong implementation treats a marked record as an
// ordinary volume: allocating a project ID, chmodding the tenant's legacy
// directory to 0777 and applying limits against a tree that exists to be deleted.
func TestALegacyCleanupRecordIsNeverProvisioned(t *testing.T) {
	requireEnvtest(t)

	poolRoot, legacyPath, volume, poolFS := legacyCleanupFixture(t, "inert", 8900, 8999)
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, volume.Spec.NodeID, fs, poolFS)

	// Reconciled twice: once is not enough to catch an implementation
	// that defers provisioning by one pass.
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(envtestCtx, reconcile.Request{
			NamespacedName: client.ObjectKey{Name: volume.Name},
		}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	got := getVolume(t, volume.Name)
	if got.Status.ProjectID != 0 {
		t.Errorf("status.projectID = %d, want 0; the agent allocated a project ID for a "+
			"record that exists only to be deleted, consuming an ID from the pool's range "+
			"and writing it into the node-global projection", got.Status.ProjectID)
	}
	if got.Status.Phase != "" {
		t.Errorf("status.phase = %q, want empty; the agent provisioned a cleanup record",
			got.Status.Phase)
	}
	if _, err := volumefs.ReadDescriptor(poolRoot, volume.Name); !errors.Is(err, fs2.ErrNotExist) {
		t.Errorf("ReadDescriptor err = %v, want fs.ErrNotExist; a descriptor under .meta "+
			"means the agent provisioned this record", err)
	}

	info, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatalf("the legacy directory is gone, and this test never deleted the volume: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o750 {
		t.Errorf("legacy directory mode = %v, want the fixture's original 0750 unchanged; "+
			"0777 would mean CreateVolumeDir ran against a tree that exists only to be "+
			"deleted", mode)
	}
	if content, err := os.ReadFile(filepath.Join(legacyPath, "tenant-data.bin")); err != nil || string(content) == "" {
		t.Errorf("the legacy content is gone or unreadable (err=%v); a cleanup record that "+
			"is never provisioned must never touch the tenant's data", err)
	}
}

// TestALegacyCleanupRecordStillReleases is the other half; without it the branch
// above could be an unconditional early return that also skips release, leaving
// every collected directory on disk and its LocalVolume undeletable.
func TestALegacyCleanupRecordStillReleases(t *testing.T) {
	requireEnvtest(t)

	_, legacyPath, volume, poolFS := legacyCleanupFixture(t, "releases", 8950, 8999)
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, volume.Spec.NodeID, fs, poolFS)

	// The pass that adds the finalizer (and, on a broken implementation,
	// would also provision).
	reconcileVolume(t, r, volume.Name)

	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("the legacy directory is gone before deletion was even requested: %v", err)
	}

	deleteAndReconcile(t, r, volume.Name)

	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy directory survived release: stat err = %v; a cleanup record's "+
			"whole purpose is to remove this directory on deletion", err)
	}

	// The record PERSISTS, reporting completion. The
	// finalizer stays for the controller's legacy GC to remove after
	// it deletes the stranded PersistentVolume.
	got := getVolume(t, volume.Name)
	if !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v; the node removed a CLEANUP record's finalizer, so legacy GC "+
			"has no signal to finish on", got.Finalizers)
	}
	if got.Status.ReleasedAt == nil {
		t.Fatalf("status.releasedAt unset after teardown; GC finishes on this field")
	}
	if got.Status.Phase != v1alpha1.VolumePhaseReleasing {
		t.Fatalf("phase = %q, want Releasing (the record IS being deleted)", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonReleased || condition.Status != metav1.ConditionFalse {
		t.Fatalf("Ready condition = %+v, want False/%s", condition, ReasonReleased)
	}
}

// TestAReleasedCleanupRecordIsNotTornDownAgain: while GC catches up,
// every resync of the record must touch neither the filesystem nor the
// object. Observed by injecting an Inspect failure AFTER the first
// release -- a second pass that re-ran release() would hit it, fault,
// and write status -- and asserting the resourceVersion is unchanged.
func TestAReleasedCleanupRecordIsNotTornDownAgain(t *testing.T) {
	requireEnvtest(t)

	poolRoot, _, volume, poolFS := legacyCleanupFixture(t, "released-idem", 9000, 9049)
	createVolume(t, volume)
	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, volume.Spec.NodeID, fs, poolFS)
	reconcileVolume(t, r, volume.Name)
	deleteAndReconcile(t, r, volume.Name)

	before := getVolume(t, volume.Name)
	if before.Status.ReleasedAt == nil {
		t.Fatalf("precondition: releasedAt unset after the first release")
	}

	// From here, any filesystem work is a fault: Inspect on the pool
	// root now fails, and release() runs Inspect before Teardown.
	poolFS.results[poolRoot] = fakeResult{err: errors.New("injected: the pool must not be inspected again")}

	result := reconcileVolume(t, r, volume.Name)
	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v; a released record must not requeue into releaseFault", result.RequeueAfter)
	}
	got := getVolume(t, volume.Name)
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("resourceVersion changed (%s -> %s); a released cleanup record was written "+
			"again, which means release() re-ran past the early return",
			before.ResourceVersion, got.ResourceVersion)
	}
}

// A node that cannot complete cleanup blocks deletion. It does
// NOT report silent success, which is what upstream does and what this
// driver exists to stop doing.
func TestVolumeReconcilerBlocksDeletionWhenCleanupFails(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "releasefail", 8400, 8499)
	volume := createVolume(t, newVolume("pvc-env-release-fail", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-release-fail"), 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	// Injected only now: provisioning needed a working ApplyLimits.
	fs.limitsErr = errors.New("injected: quotactl failed")

	result := deleteAndReconcile(t, r, volume.Name)
	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; a blocked deletion must keep retrying")
	}

	got := getVolume(t, volume.Name)
	if !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v, want %s retained; releasing it here reports a "+
			"deletion that did not happen", got.Finalizers, FinalizerNodeCleanup)
	}
	if got.Status.Phase != v1alpha1.VolumePhaseReleasing {
		t.Fatalf("phase = %q, want Releasing — the volume IS being deleted, and "+
			"reporting Pending would say the opposite", got.Status.Phase)
	}
}

// Without the pool we cannot find.meta, so the descriptor cannot be
// marked Releasing and cleanup cannot be completed.
func TestVolumeReconcilerBlocksDeletionWhenThePoolIsGone(t *testing.T) {
	requireEnvtest(t)

	createNode(t, "env-vol-relnopool", map[string]string{
		"kubernetes.io/hostname": "env-vol-relnopool",
	})

	volume := newVolume("pvc-env-relnopool", "env-vol-relnopool",
		"a-pool-that-does-not-exist", "/mnt/nowhere/pvc-env-relnopool", 1<<30)
	volume.Finalizers = []string{FinalizerNodeCleanup}
	createVolume(t, volume)

	r := envVolumeReconciler(t, "env-vol-relnopool", newFakeVolumeFilesystem(), &fakeFilesystem{})
	deleteAndReconcile(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v, want %s retained", got.Finalizers, FinalizerNodeCleanup)
	}
	if condition := volumeReadyCondition(t, got); condition == nil || condition.Reason != ReasonPoolNotFound {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonPoolNotFound)
	}
}

// Teardown is resumable after a crash between steps, which is also the state a
// node recreated clean presents for every volume it still holds a CR for.
func TestVolumeReconcilerFinishesAnInterruptedTeardown(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "resume", 8500, 8599)

	volume := newVolume("pvc-env-resume", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-resume"), 1<<30)
	volume.Finalizers = []string{FinalizerNodeCleanup}
	createVolume(t, volume)
	volume.Status.ProjectID = 8550
	volume.Status.Phase = v1alpha1.VolumePhaseReady
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the surviving allocation: %v", err)
	}

	// Nothing on disk: no directory, no descriptor, no.meta at all.
	fs := newFakeVolumeFilesystem()
	fs.limits[8550] = VolumeUsage{BlockLimit: 1 << 30, InodeLimit: 262144}

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	deleteAndReconcile(t, r, volume.Name)

	var gone v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &gone); !apierrors.IsNotFound(err) {
		t.Fatalf("the object still exists with finalizers %v; err = %v; a wiped pool "+
			"must not block finalizer removal forever", gone.Finalizers, err)
	}
	if limits := fs.limits[8550]; limits.BlockLimit != 0 || limits.InodeLimit != 0 {
		t.Fatalf("limits[8550] = %+v, want both cleared before the ID becomes "+
			"reusable; a phantom limit attached to a free project ID is what makes "+
			"the next debugging session much harder than it needs to be", limits)
	}
}

func TestVolumeReconcilerProjectsAllocationsForXfsQuota(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "projection", 8600, 8699)
	volumePath := filepath.Join(poolRoot, "pvc-env-projection")
	volume := createVolume(t, newVolume("pvc-env-projection", nodeName, poolName, volumePath, 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	projects := readFileString(t, r.Projection.ProjectsPath)
	if !strings.Contains(projects, "8600:"+volumePath) {
		t.Fatalf("/etc/projects = %q, want it to contain %q", projects, "8600:"+volumePath)
	}
	projid := readFileString(t, r.Projection.ProjidPath)
	if !strings.Contains(projid, volume.Name+":8600") {
		t.Fatalf("/etc/projid = %q, want it to contain %q", projid, volume.Name+":8600")
	}
}

// A resync that allocated nothing must not rewrite two node-global files.
// The sentinel is IN range, so a sync would remove it — which makes its
// survival proof that no sync ran.
func TestVolumeReconcilerDoesNotRewriteTheProjectionOnAnUnchangedResync(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "projstable", 8700, 8799)
	volume := createVolume(t, newVolume("pvc-env-projstable", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-projstable"), 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	const sentinel = "8799:/sentinel-that-a-sync-would-remove\n"
	existing := readFileString(t, r.Projection.ProjectsPath)
	if err := os.WriteFile(r.Projection.ProjectsPath, []byte(existing+sentinel), 0o644); err != nil {
		t.Fatalf("seeding the sentinel: %v", err)
	}

	reconcileVolume(t, r, volume.Name)

	if got := readFileString(t, r.Projection.ProjectsPath); !strings.Contains(got, sentinel) {
		t.Fatalf("/etc/projects = %q, the sentinel is gone — the projection was "+
			"rewritten on a resync that allocated nothing", got)
	}
}

// An agent restarting mid-provision resumes; the project ID is already in status,
// so nothing is reallocated. The seeded ID is deliberately outside the pool's
// range, so an implementation that reallocated — or that reallocated only when the
// stored ID looked wrong — produces a different value.
func TestVolumeReconcilerResumesWithoutReallocating(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "resumealloc", 9000, 9099)
	volumePath := filepath.Join(poolRoot, "pvc-env-resumealloc")

	volume := createVolume(t, newVolume("pvc-env-resumealloc", nodeName, poolName, volumePath, 1<<30))
	volume.Status.ProjectID = 9500
	volume.Status.Phase = v1alpha1.VolumePhasePending
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the interrupted provision: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.ProjectID != 9500 {
		t.Fatalf("projectID = %d, want it left at 9500; the CR is the source of "+
			"truth and IDs are never re-derived", got.Status.ProjectID)
	}
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
	if fs.stamps[volumePath] != 9500 {
		t.Fatalf("stamps[%s] = %d, want 9500", volumePath, fs.stamps[volumePath])
	}
}

// Two volumes on one node must not receive the same ID: reconciling in sequence,
// the second allocation observes the first's already-committed ID.
func TestVolumeReconcilerAllocatesDistinctIDs(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "distinct", 9100, 9199)

	first := createVolume(t, newVolume("pvc-env-distinct-a", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-distinct-a"), 1<<30))
	second := createVolume(t, newVolume("pvc-env-distinct-b", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-distinct-b"), 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, first.Name)
	reconcileVolume(t, r, second.Name)

	gotFirst := getVolume(t, first.Name)
	gotSecond := getVolume(t, second.Name)
	if gotFirst.Status.ProjectID != 9100 {
		t.Fatalf("first projectID = %d, want 9100", gotFirst.Status.ProjectID)
	}
	if gotSecond.Status.ProjectID != 9101 {
		t.Fatalf("second projectID = %d, want 9101; it did not observe the first "+
			"volume's allocation", gotSecond.Status.ProjectID)
	}
}

// The node applies the new bhard when
// spec.requestedBytes changes. The reconciler is level-triggered, so this
// works without the CSI plumbing above it.
func TestVolumeReconcilerReappliesLimitsOnExpansion(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "expand", 9200, 9299)
	volume := createVolume(t, newVolume("pvc-env-expand", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-expand"), 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	if limits := fs.limits[9200]; limits.BlockLimit != 1<<30 {
		t.Fatalf("limits[9200].BlockLimit = %d, want %d", limits.BlockLimit, uint64(1<<30))
	}

	current := getVolume(t, volume.Name)
	current.Spec.RequestedBytes = 4 << 30
	if err := envClient.Update(envtestCtx, &current); err != nil {
		t.Fatalf("expanding: %v", err)
	}
	reconcileVolume(t, r, volume.Name)

	if limits := fs.limits[9200]; limits.BlockLimit != 4<<30 {
		t.Fatalf("limits[9200].BlockLimit = %d, want %d after expansion",
			limits.BlockLimit, uint64(4<<30))
	}
	got := getVolume(t, volume.Name)
	// 262144 per GiB x 4 GiB.
	if got.Status.InodeLimit != 1048576 {
		t.Fatalf("inodeLimit = %d, want 1048576 re-derived from the new size",
			got.Status.InodeLimit)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("observedGeneration = %d, want %d", got.Status.ObservedGeneration, got.Generation)
	}
	if got.Generation < 2 {
		t.Fatalf("generation = %d; the fixture must have edited the spec, or "+
			"observedGeneration hardcoded to 1 would pass the check above", got.Generation)
	}
}

// A second reconcile of an unchanged volume changes nothing — in particular it
// does not reset lastTransitionTime, the only record of when a volume became ready.
func TestVolumeReconcilerIsStableAcrossReconciles(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "stable", 9300, 9399)
	volume := createVolume(t, newVolume("pvc-env-stable", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-stable"), 1<<30))

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)
	first := getVolume(t, volume.Name)

	// Backdate the stored condition directly, then read it back through
	// the same client round trip the assertion below will use, so the
	// reference value reflects whatever precision the storage path
	// applies — that is why the historical value is re-read rather than
	// reused from the in-memory mutation below.
	cond := volumeReadyCondition(t, first)
	if cond == nil {
		t.Fatal("no Ready condition after the first reconcile")
	}
	cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	if err := envClient.Status().Update(envtestCtx, &first); err != nil {
		t.Fatalf("backdating the Ready condition: %v", err)
	}
	historical := volumeReadyCondition(t, getVolume(t, volume.Name))
	if historical == nil {
		t.Fatal("no Ready condition after backdating")
	}

	reconcileVolume(t, r, volume.Name)
	second := getVolume(t, volume.Name)
	secondCondition := volumeReadyCondition(t, second)
	if secondCondition == nil {
		t.Fatal("no Ready condition after the second reconcile")
	}

	if second.Status.ProjectID != first.Status.ProjectID {
		t.Fatalf("projectID moved from %d to %d", first.Status.ProjectID, second.Status.ProjectID)
	}
	if second.Status.Phase != first.Status.Phase {
		t.Fatalf("phase moved from %q to %q", first.Status.Phase, second.Status.Phase)
	}
	if !secondCondition.LastTransitionTime.Equal(&historical.LastTransitionTime) {
		t.Fatalf("lastTransitionTime moved from %v to %v; rebuilding the condition "+
			"slice from empty destroys the only record of when the volume broke",
			historical.LastTransitionTime, secondCondition.LastTransitionTime)
	}
}

// The agent runs as root, and spec.path is what reaches os.Chmod(0777) and
// os.RemoveAll. The CRD constrains it only with startsWith('/'), so nothing but
// this check stops a LocalVolume naming /var/lib/kubelet.
func TestVolumeReconcilerRefusesAPathOutsideItsPool(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "escape", 9400, 9499)

	cases := []struct {
		name       string
		volumeName string
		victim     string
	}{
		{
			name:       "a sibling sharing the pool root as a string prefix",
			volumeName: "pvc-env-escape-sibling",
			victim:     poolRoot + "-evil",
		},
		{
			name:       "an unrelated directory elsewhere on the node",
			volumeName: "pvc-env-escape-elsewhere",
			victim:     filepath.Join(t.TempDir(), "kubelet"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Mkdir(tc.victim, 0o700); err != nil {
				t.Fatalf("seeding the victim directory: %v", err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(tc.victim) })
			payload := filepath.Join(tc.victim, "data")
			if err := os.WriteFile(payload, []byte("someone else's data\n"), 0o600); err != nil {
				t.Fatalf("seeding the victim's contents: %v", err)
			}

			volume := createVolume(t, newVolume(tc.volumeName, nodeName, poolName, tc.victim, 1<<30))

			fs := newFakeVolumeFilesystem()
			r := envVolumeReconciler(t, nodeName, fs, poolFS)
			result := reconcileVolume(t, r, volume.Name)

			if result.RequeueAfter != 0 {
				t.Fatalf("RequeueAfter = %v, want 0; spec.path is immutable, so "+
					"waiting cannot fix this", result.RequeueAfter)
			}

			got := getVolume(t, volume.Name)
			if got.Status.Phase != v1alpha1.VolumePhaseFailed {
				t.Fatalf("phase = %q, want Failed (condition: %+v)",
					got.Status.Phase, volumeReadyCondition(t, got))
			}
			if condition := volumeReadyCondition(t, got); condition == nil ||
				condition.Status != metav1.ConditionFalse ||
				condition.Reason != ReasonVolumePathOutsidePool {
				t.Fatalf("Ready condition = %+v, want False/%s",
					condition, ReasonVolumePathOutsidePool)
			}

			info, err := os.Stat(tc.victim)
			if err != nil {
				t.Fatalf("the victim directory is gone: %v", err)
			}
			if mode := info.Mode().Perm(); mode != 0o700 {
				t.Fatalf("victim mode = %v, want %v; the directory was chmod'd to "+
					"world-writable before anything checked whether it belongs to "+
					"this pool", mode, os.FileMode(0o700))
			}
			if _, err := os.Stat(payload); err != nil {
				t.Fatalf("the victim's contents are gone: %v", err)
			}
			if len(fs.stamps) != 0 {
				t.Fatalf("the filesystem was stamped (%v); nothing outside the pool "+
					"may be touched", fs.stamps)
			}
			if got.Status.ProjectID != 0 {
				t.Fatalf("projectID = %d, want 0; no ID is spent on a volume that "+
					"will never be provisioned", got.Status.ProjectID)
			}
		})
	}
}

// The same guard has to sit ahead of the release path, which is where
// os.RemoveAll lives. The finalizer is seeded by hand because a volume
// rejected on its first pass never acquires one — this is the volume that
// was claimed before the check existed, which is exactly the object an
// upgrade lands on.
func TestVolumeReconcilerDoesNotRemoveADirectoryOutsideItsPool(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "escapedel", 9500, 9599)

	victim := poolRoot + "-evil"
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatalf("seeding the victim directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(victim) })
	payload := filepath.Join(victim, "data")
	if err := os.WriteFile(payload, []byte("someone else's data\n"), 0o600); err != nil {
		t.Fatalf("seeding the victim's contents: %v", err)
	}

	volume := newVolume("pvc-env-escapedel", nodeName, poolName, victim, 1<<30)
	volume.Finalizers = []string{FinalizerNodeCleanup}
	createVolume(t, volume)

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	deleteAndReconcile(t, r, volume.Name)

	if _, err := os.Stat(payload); err != nil {
		t.Fatalf("the victim's contents were removed by the release path: %v", err)
	}

	got := getVolume(t, volume.Name)
	if !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v, want %s retained; releasing it here would report "+
			"a cleanup that must never be performed", got.Finalizers, FinalizerNodeCleanup)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonVolumePathOutsidePool {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonVolumePathOutsidePool)
	}
}

// An empty mount point does not establish that data on the unmounted disk was
// removed. Keep the finalizer until teardown can inspect the pool filesystem.
func TestVolumeReconcilerBlocksDeletionWhenThePoolIsUnusable(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "unmounted", 9600, 9699)
	volumePath := filepath.Join(poolRoot, "pvc-env-unmounted")

	volume := createVolume(t, newVolume("pvc-env-unmounted", nodeName, poolName, volumePath, 1<<30))
	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	reconcileVolume(t, r, volume.Name)

	if _, err := os.Stat(volumePath); err != nil {
		t.Fatalf("the volume was never provisioned, so refusing to release it "+
			"proves nothing: %v", err)
	}

	// The disk went away under a mount point that still exists as a plain
	// directory: statfs answers, and it answers about the root filesystem.
	poolFS.results[poolRoot] = fakeResult{err: quota.ErrNotXFS}

	result := deleteAndReconcile(t, r, volume.Name)
	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; a blocked deletion must keep retrying")
	}

	got := getVolume(t, volume.Name)
	if !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v, want %s retained; the CR would otherwise "+
			"disappear reporting a deletion that never reached the data",
			got.Finalizers, FinalizerNodeCleanup)
	}
	if got.Status.Phase != v1alpha1.VolumePhaseReleasing {
		t.Fatalf("phase = %q, want Releasing", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonFilesystemError {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonFilesystemError)
	}
	if _, err := os.Stat(volumePath); err != nil {
		t.Fatalf("the volume directory was removed against an unusable pool: %v", err)
	}
	if _, err := volumefs.ReadDescriptor(poolRoot, volume.Name); err != nil {
		t.Fatalf("the descriptor was removed against an unusable pool: %v", err)
	}
}

// setLocalVolumeNodeReady publishes this node's LocalVolumeNode with the
// given Ready condition — the object NodeReconciler owns, and the only
// place its split-brain verdict is recorded.
func setLocalVolumeNodeReady(t *testing.T, name string, status metav1.ConditionStatus, reason, message string) {
	t.Helper()

	lvn := &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
	err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, lvn)
	switch {
	case apierrors.IsNotFound(err):
		lvn = &v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := envClient.Create(envtestCtx, lvn); err != nil {
			t.Fatalf("creating LocalVolumeNode %s: %v", name, err)
		}
		t.Cleanup(func() { _ = envClient.Delete(envtestCtx, lvn) })
	case err != nil:
		t.Fatalf("reading LocalVolumeNode %s: %v", name, err)
	}

	meta.SetStatusCondition(&lvn.Status.Conditions, metav1.Condition{
		Type:    ConditionReady,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
	if err := envClient.Status().Update(envtestCtx, lvn); err != nil {
		t.Fatalf("updating LocalVolumeNode %s status: %v", name, err)
	}
}

// Under a duplicate identity both agents claim the same LocalVolumes and each
// provisions against its own disk. NodeReconciler detects it but ReadyCheck only
// gates the kubelet probe; it stops no reconciler. This is also the one case
// MaxConcurrentReconciles: 1 does nothing for, since serialisation is per-process.
func TestVolumeReconcilerDefersWhileTheNodeIdentityIsDuplicated(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "duplicate", 9700, 9799)
	volumePath := filepath.Join(poolRoot, "pvc-env-duplicate")

	setLocalVolumeNodeReady(t, nodeName, metav1.ConditionFalse, ReasonDuplicateNodeIdentity,
		"node identity kubernetes.io/hostname="+nodeName+" is also claimed by [other-node]")

	volume := createVolume(t, newVolume("pvc-env-duplicate", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; a split brain is resolved by an operator " +
			"relabelling a node, so the volume has to keep looking")
	}

	got := getVolume(t, volume.Name)
	if len(got.Finalizers) != 0 {
		t.Fatalf("finalizers = %v; this node must not claim a volume while another "+
			"node answers to the same identity", got.Finalizers)
	}
	if got.Status.ProjectID != 0 {
		t.Fatalf("projectID = %d, want 0; two agents allocating from one range is "+
			"exactly the collision the range allocator must prevent", got.Status.ProjectID)
	}
	if len(fs.stamps) != 0 {
		t.Fatalf("the filesystem was stamped (%v); neither agent serves under a "+
			"duplicate identity", fs.stamps)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("the volume directory was created against the wrong disk: stat err = %v", err)
	}

	// The operator relabels the other node, and NodeReconciler publishes a
	// clean verdict. The same volume must now go through.
	setLocalVolumeNodeReady(t, nodeName, metav1.ConditionTrue, ReasonReady,
		"all assigned pools are usable")

	reconcileVolume(t, r, volume.Name)

	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready once the duplicate is cleared (condition: %+v)",
			got.Status.Phase, volumeReadyCondition(t, got))
	}
}

// The per-resync suppression compares status.projectID before and after the pass,
// which is right for a resync and wrong for the first pass after a restart: every
// existing volume already carries its ID, so nothing differs and no sync fires —
// leaving the projection empty until the next NEW volume is created.
func TestVolumeReconcilerRebuildsTheProjectionAfterARestart(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "restart", 9800, 9899)
	volumePath := filepath.Join(poolRoot, "pvc-env-restart")

	volume := createVolume(t, newVolume("pvc-env-restart", nodeName, poolName, volumePath, 1<<30))
	volume.Status.ProjectID = 9850
	volume.Status.Phase = v1alpha1.VolumePhaseReady
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the already-provisioned volume: %v", err)
	}
	if err := os.Mkdir(volumePath, 0o777); err != nil {
		t.Fatalf("seeding the volume directory: %v", err)
	}

	// A fresh process: nothing about this reconciler has ever written the
	// two files, and this volume's ID does not change during the pass.
	fs := newFakeVolumeFilesystem()
	fs.stamps[volumePath] = 9850
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	projects := readFileString(t, r.Projection.ProjectsPath)
	if !strings.Contains(projects, "9850:"+volumePath) {
		t.Fatalf("/etc/projects = %q, want it to contain %q; the first pass after "+
			"a restart allocates nothing, so the suppression alone leaves both "+
			"files empty for every volume the node already has",
			projects, "9850:"+volumePath)
	}
	projid := readFileString(t, r.Projection.ProjidPath)
	if !strings.Contains(projid, volume.Name+":9850") {
		t.Fatalf("/etc/projid = %q, want it to contain %q", projid, volume.Name+":9850")
	}
}

// provision computes exceedsRequest, writes the descriptor, and a failing
// descriptor write faults out — persisting the freshly computed field while
// syncLabels, which sits after it, is never reached. The work list then drifts out
// of step with the field it mirrors, in both directions.
func TestVolumeReconcilerKeepsTheExceedsLabelInStepAcrossAFault(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "faultlabel", 9900, 9999)
	volume := createVolume(t, newVolume("pvc-env-faultlabel", nodeName, poolName,
		filepath.Join(poolRoot, "pvc-env-faultlabel"), 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready before the pool is broken (condition: %+v)",
			got.Status.Phase, volumeReadyCondition(t, got))
	}

	metaDir := volumefs.MetaDir(poolRoot)
	if err := os.RemoveAll(metaDir); err != nil {
		t.Fatalf("clearing .meta: %v", err)
	}
	if err := os.WriteFile(metaDir, []byte("not a directory\n"), 0o600); err != nil {
		t.Fatalf("blocking the descriptor write: %v", err)
	}

	overRequest := fs.limits[9900]
	overRequest.BlockBytes = 4 << 30 // against a 1 GiB request.
	fs.limits[9900] = overRequest

	result := reconcileVolume(t, r, volume.Name)
	if result.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero; a failed descriptor write is retried")
	}

	got := getVolume(t, volume.Name)
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonFilesystemError {
		t.Fatalf("Ready condition = %+v, want reason %s; the fixture did not "+
			"actually break the descriptor write", condition, ReasonFilesystemError)
	}
	if !got.Status.ExceedsRequest {
		t.Fatal("status.exceedsRequest is false for 4 GiB used against a 1 GiB " +
			"request; the fault persisted the field, so the label has something " +
			"to be out of step with")
	}
	if got.Labels[LabelExceedsRequest] != "true" {
		t.Fatalf("labels = %v, want %s=true alongside status.exceedsRequest; "+
			"the preflight work list is selected on the label, so a volume missing from "+
			"it is a volume nobody looks at", got.Labels, LabelExceedsRequest)
	}

	// The other direction. The pool is still broken, so the only thing
	// that can change is the label.
	backUnder := fs.limits[9900]
	backUnder.BlockBytes = 1 << 20
	fs.limits[9900] = backUnder

	reconcileVolume(t, r, volume.Name)

	got = getVolume(t, volume.Name)
	if got.Status.ExceedsRequest {
		t.Fatal("status.exceedsRequest is true for 1 MiB used against a 1 GiB request")
	}
	if _, present := got.Labels[LabelExceedsRequest]; present {
		t.Fatalf("labels = %v, want %s gone; a volume that stops exceeding must "+
			"leave the work list, or the list an operator is working through "+
			"never drains", got.Labels, LabelExceedsRequest)
	}
}

// The claim reaching the descriptor is the whole point of the
// `claim` field, and the only proof that the controller→agent→disk path
// carries it. Asserting it on the CR alone would prove nothing: the CR is
// where the controller PUT it.
func TestReconcileWritesTheClaimIntoTheDescriptor(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "claim", 10000, 10099)
	volumePath := filepath.Join(poolRoot, "pvc-env-prov-claim")

	volume := newVolume("pvc-env-prov-claim", nodeName, poolName, volumePath, 1<<30)
	volume.Spec.Claim = &v1alpha1.ClaimRef{
		Namespace: "prod",
		Name:      "data-postgres-0",
		UID:       "8f2c1b9e-0000-0000-0000-000000000000",
	}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}

	descriptor, err := volumefs.ReadDescriptor(poolRoot, volume.Name)
	if err != nil {
		t.Fatalf("reading the descriptor: %v", err)
	}
	if descriptor.Claim == nil {
		t.Fatal("the descriptor's claim is null although the volume carries one")
	}
	if descriptor.Claim.Namespace != "prod" || descriptor.Claim.Name != "data-postgres-0" {
		t.Fatalf("descriptor claim = %+v, want {Namespace:prod Name:data-postgres-0}", descriptor.Claim)
	}

	// The UID is deliberately dropped. Asserting its absence
	// is what stops a later "helpful" addition from changing the on-disk
	// format without anyone deciding to.
	raw, err := os.ReadFile(volumefs.DescriptorPath(poolRoot, volume.Name))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "8f2c1b9e") {
		t.Fatalf("the descriptor carries the claim UID; it records namespace and name only:\n%s", raw)
	}
}

// A volume whose directory a publish has narrowed keeps that mode across a
// reconcile, and status reports it. Two assertions catch two wrong
// implementations: a constant "0777" in applyUsage fails the status check, and an
// unconditional chmod in CreateVolumeDir fails the on-disk one — whose failure
// mode is a group-restricted volume silently becoming world-writable.
func TestVolumeReconcilerKeepsAndReportsAPublishedMode(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "published-mode", 10100, 10199)
	volumePath := filepath.Join(poolRoot, "pvc-env-published-mode")

	volume := createVolume(t, newVolume("pvc-env-published-mode", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// First pass: provision normally. The directory does not exist yet,
	// so this is the path that creates it at the floor.
	reconcileVolume(t, r, volume.Name)

	// kubelet publishes with an fsGroup.
	if _, err := volumefs.ApplyPublishMode(volumePath, int64(os.Getgid()), true); err != nil {
		t.Fatalf("ApplyPublishMode: %v", err)
	}

	// The next resync.
	reconcileVolume(t, r, volume.Name)

	if got, err := volumefs.ReadVolumeMode(volumePath); err != nil {
		t.Fatal(err)
	} else if got != volumefs.ModeGroupSetgid {
		t.Fatalf("on-disk mode = %q after a reconcile, want %q — the reconcile widened "+
			"a group-restricted volume back to world-writable",
			got, volumefs.ModeGroupSetgid)
	}

	var reconciled v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &reconciled); err != nil {
		t.Fatal(err)
	}
	if reconciled.Status.AppliedMode != volumefs.ModeGroupSetgid {
		t.Fatalf("status.appliedMode = %q, want %q — the field asserts a mode the "+
			"kernel does not hold", reconciled.Status.AppliedMode, volumefs.ModeGroupSetgid)
	}
}

// status.appliedMode reports the mode AFTER provisioning's own repair of a
// pre-existing directory, not the mode it happened to carry beforehand.
func TestVolumeReconcilerReportsTheModeAfterProvisioningsOwnRepair(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "mode-after-repair", 10200, 10299)
	volumePath := filepath.Join(poolRoot, "pvc-env-mode-after-repair")

	// Pre-existing and non-setgid: CreateVolumeDir's unconditional pass
	// repairs this, unlike a directory a publish narrowed.
	if err := os.Mkdir(volumePath, 0o750); err != nil {
		t.Fatalf("seeding the pre-existing directory: %v", err)
	}
	if err := os.Chmod(volumePath, 0o750); err != nil {
		t.Fatalf("seeding the pre-existing mode: %v", err)
	}

	volume := createVolume(t, newVolume("pvc-env-mode-after-repair", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	// No stamp seeded: fs.stamps[volumePath] is the zero value, so
	// VerifyStamp reports "never stamped" rather than a collision, and
	// provision proceeds past the unconditional CreateVolumeDir instead
	// of returning early from the collision check.
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)

	// Not redundant with the status assertion below: this is what proves
	// CreateVolumeDir actually repaired the directory, which is what
	// makes the status assertion mean anything. Without it, a fixture
	// that somehow left the directory un-repaired would pass both
	// orderings identically and this test would be vacuously green.
	info, err := os.Stat(volumePath)
	if err != nil {
		t.Fatalf("stat %s: %v", volumePath, err)
	}
	if mode := info.Mode().Perm(); mode != 0o777 {
		t.Fatalf("on-disk mode = %v, want 0777 — provisioning's unconditional repair "+
			"did not run, so the status assertion below would prove nothing", mode)
	}

	var reconciled v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: volume.Name}, &reconciled); err != nil {
		t.Fatal(err)
	}
	if reconciled.Status.AppliedMode != volumefs.ModeWorldWritable {
		t.Fatalf("status.appliedMode = %q, want %q — the mode was read before "+
			"provisioning's own repair overwrote it, not after",
			reconciled.Status.AppliedMode, volumefs.ModeWorldWritable)
	}
}

// newAdoptedVolume is newVolume with provenance flipped, for the Stamping
// phase tests below. Every other field -- overcommit, quota mode -- stays
// the ordinary default; only provenance decides whether provision enters
// the walk.
func newAdoptedVolume(name, nodeID, poolName, path string, requestedBytes int64) *v1alpha1.LocalVolume {
	volume := newVolume(name, nodeID, poolName, path, requestedBytes)
	volume.Spec.Provenance = v1alpha1.ProvenanceAdopted
	return volume
}

// adoptedDir creates the existing tree an adopted volume's fixture points at.
func adoptedDir(t *testing.T, path string) string {
	t.Helper()
	if err := os.Mkdir(path, 0o777); err != nil {
		t.Fatalf("creating the adopted volume's existing tree at %s: %v", path, err)
	}
	return path
}

// TestAdoptedVolumeStampsBeforeGoingReady asserts an Adopted volume
// passes through Stamping and only reaches Ready once the walk reports
// Completed. A native volume must NOT enter Stamping at all -- a
// directory this reconcile just created has no pre-existing contents.
func TestAdoptedVolumeStampsBeforeGoingReady(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-ready", 10300, 10399)

	adoptedPath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-ready"))
	adopted := createVolume(t, newAdoptedVolume("pvc-env-adopt-ready", nodeName, poolName, adoptedPath, 1<<30))

	nativePath := filepath.Join(poolRoot, "pvc-env-adopt-ready-native")
	native := createVolume(t, newVolume("pvc-env-adopt-ready-native", nodeName, poolName, nativePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// The fake's default StampTree completes in one slice, so a single
	// reconcile is enough to reach Ready for the adopted volume.
	reconcileVolume(t, r, adopted.Name)

	got := getVolume(t, adopted.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("adopted volume phase = %q, want Ready once the walk reports Completed "+
			"(condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
	if got.Status.StampCursor != "" {
		t.Fatalf("stampCursor = %q, want cleared on completion", got.Status.StampCursor)
	}
	if calls := fs.stampTreeCalls(); len(calls) != 1 {
		t.Fatalf("StampTree was called %d times for the adopted volume, want exactly 1", len(calls))
	}

	// A native volume must never call StampTree at all: this reconcile
	// just created its directory, so it has no pre-existing contents to
	// walk.
	reconcileVolume(t, r, native.Name)

	gotNative := getVolume(t, native.Name)
	if gotNative.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("native volume phase = %q, want Ready", gotNative.Status.Phase)
	}
	if calls := fs.stampTreeCalls(); len(calls) != 1 {
		t.Fatalf("StampTree was called %d times after reconciling a NATIVE volume, want "+
			"still 1 -- a freshly created directory has nothing pre-existing to walk", len(calls))
	}
}

// TestAdoptedVolumeDoesNotRewalkAfterATransientFault is a measurement rather than
// an argument. While the walk was gated on phase != Ready, a volume knocked out of
// Ready re-walked its whole tree — and since NodePublishVolume refuses a non-Ready
// volume, that is a refused mount on migrated production data for the duration.
func TestAdoptedVolumeDoesNotRewalkAfterATransientFault(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-nofault-rewalk", 10800, 10899)
	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-nofault-rewalk"))
	volume := createVolume(t, newAdoptedVolume("pvc-env-adopt-nofault-rewalk", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// Drive the walk to completion FOR REAL, through the reconciler --
	// not by seeding status.stampCompletedAt directly. A test that seeds
	// the mark itself never exercises the completion site that is
	// supposed to set it, and would keep passing even if that site were
	// deleted.
	reconcileVolume(t, r, volume.Name)

	completedOnce := getVolume(t, volume.Name)
	if completedOnce.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q after the first reconcile, want Ready -- the fake's default "+
			"StampTree completes in one slice", completedOnce.Status.Phase)
	}
	if completedOnce.Status.StampCompletedAt == nil {
		t.Fatalf("stampCompletedAt is nil after a completed walk; the completion site must " +
			"set it for this test's later assertion to mean anything")
	}
	callsAfterFirstWalk := len(fs.stampTreeCalls())

	// Knock it out of Ready the way a transient fault does.
	completedOnce.Status.Phase = v1alpha1.VolumePhasePending
	if err := envClient.Status().Update(envtestCtx, &completedOnce); err != nil {
		t.Fatalf("faulting the volume: %v", err)
	}

	// Reconcile. The tree must NOT be walked again.
	reconcileVolume(t, r, volume.Name)
	if got := len(fs.stampTreeCalls()) - callsAfterFirstWalk; got != 0 {
		t.Errorf("StampTree was called %d more times after a transient fault on a volume "+
			"whose walk had already completed; want 0 -- a re-walk knocks the volume into "+
			"Stamping, and NodePublishVolume (internal/node/csi/publish.go) turns that into a refused mount", got)
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase == v1alpha1.VolumePhaseStamping {
		t.Errorf("volume re-entered Stamping after a transient fault; its walk had already completed")
	}
}

// TestStampingSlicePersistsItsCursorAndRequeues drives a fake whose StampTree
// returns Completed: false, and asserts the volume is left Stamping with its cursor
// persisted and the slice requeued.
func TestStampingSlicePersistsItsCursorAndRequeues(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-slice", 10400, 10499)
	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-slice"))
	volume := createVolume(t, newAdoptedVolume("pvc-env-adopt-slice", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 3, Cursor: "a/b", Completed: false},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != StampSliceRequeue {
		t.Fatalf("result = %+v, want RequeueAfter: %v -- a slice that ran out of budget "+
			"schedules its next slice rather than looping inside this call",
			result, StampSliceRequeue)
	}
	// The half of this assertion that carries meaning: a Stamping slice
	// must NOT fall back to the ordinary resync period, or a walk would
	// advance one slice per ResyncPeriod.
	if result.RequeueAfter == r.resyncPeriod() {
		t.Fatalf("result.RequeueAfter = %v, the resync period -- a Stamping slice must "+
			"come back promptly, not at the next ordinary resync", result.RequeueAfter)
	}

	// Exactly one call per reconcile. This is a shape assertion, not a
	// discriminator: an implementation that looped internally would never
	// reach this line at all (see the note on this function).
	if calls := fs.stampTreeCalls(); len(calls) != 1 {
		t.Fatalf("StampTree was called %d times in one reconcile, want exactly 1 -- "+
			"the reconcile must return after one slice, not loop internally", len(calls))
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseStamping {
		t.Fatalf("phase = %q, want %q", got.Status.Phase, v1alpha1.VolumePhaseStamping)
	}
	if got.Status.StampCursor != "a/b" {
		t.Fatalf("stampCursor = %q, want %q persisted from the slice's progress", got.Status.StampCursor, "a/b")
	}
	if got.Status.VisitedInodes != 3 {
		t.Fatalf("visitedInodes = %d, want 3", got.Status.VisitedInodes)
	}
	condition := volumeReadyCondition(t, got)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != ReasonStamping {
		t.Fatalf("Ready condition = %+v, want False/%s", condition, ReasonStamping)
	}
}

// Asserts the SECOND slice is called with ResumeAfterPath equal to what the first
// persisted. Asserting only the final phase would pass for an implementation that
// restarts from scratch every slice, which terminates on a small fixture and never
// on a large one.
func TestStampingResumesFromThePersistedCursor(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-resume", 10600, 10699)
	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-resume"))
	volume := createVolume(t, newAdoptedVolume("pvc-env-adopt-resume", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 2, Cursor: "a/b", Completed: false},
		{InodesStamped: 5, Cursor: "z", Completed: true},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)
	reconcileVolume(t, r, volume.Name)

	calls := fs.stampTreeCalls()
	if len(calls) != 2 {
		t.Fatalf("StampTree was called %d times across two reconciles, want exactly 2", len(calls))
	}
	if calls[0].opts.ResumeAfterPath != "" {
		t.Fatalf("first slice's ResumeAfterPath = %q, want empty -- nothing persisted yet",
			calls[0].opts.ResumeAfterPath)
	}
	if calls[1].opts.ResumeAfterPath != "a/b" {
		t.Fatalf("second slice's ResumeAfterPath = %q, want %q -- the cursor the FIRST "+
			"slice persisted; an implementation that restarts from scratch every slice "+
			"would pass empty here, which terminates on this small fixture and never "+
			"terminates on a large one", calls[1].opts.ResumeAfterPath, "a/b")
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready after the second, completing slice", got.Status.Phase)
	}
}

// TestStampingClearsTheCursorOnCompletion pins the privacy property: the
// cursor holds a filename from the tenant's data and this object is
// cluster-scoped, so it is bounded to the migration window.
func TestStampingClearsTheCursorOnCompletion(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-clear", 10700, 10799)
	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-clear"))
	volume := createVolume(t, newAdoptedVolume("pvc-env-adopt-clear", nodeName, poolName, volumePath, 1<<30))

	// Seed status as though a previous slice already ran: a project ID
	// allocated, phase Stamping, and a cursor holding a tenant filename.
	volume.Status.ProjectID = 10700
	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	volume.Status.StampCursor = "customer-data/secret-report.csv"
	volume.Status.VisitedInodes = 10
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the in-progress status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 1, Cursor: ".", Completed: true},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)

	calls := fs.stampTreeCalls()
	if len(calls) != 1 || calls[0].opts.ResumeAfterPath != "customer-data/secret-report.csv" {
		t.Fatalf("StampTree calls = %+v, want one call resuming from the seeded cursor", calls)
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready", got.Status.Phase)
	}
	if got.Status.StampCursor != "" {
		t.Fatalf("stampCursor = %q, want cleared on completion -- it held a filename from "+
			"the tenant's own data and this object is cluster-scoped", got.Status.StampCursor)
	}
}

// TestAFailedStampTreeFaultsTheVolume pins the distinction StampTree exists to
// draw: a genuine walk failure is a filesystem fault, a budget expiry is not. A
// budget expiry comes back as partial progress with a nil error, deliberately, or
// every slice of a long walk would look like a fault.
func TestAFailedStampTreeFaultsTheVolume(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-fault", 10900, 10999)
	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-fault"))
	volume := createVolume(t, newAdoptedVolume("pvc-env-adopt-fault", nodeName, poolName, volumePath, 1<<30))

	// Seeded mid-walk so "the cursor was not advanced" is a real
	// assertion rather than two empty strings compared to each other.
	volume.Status.ProjectID = 10900
	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	volume.Status.StampCursor = "a/b"
	volume.Status.VisitedInodes = 7
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the in-progress status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	fs.stampTreeErr = errors.New("setting the project on a/c: input/output error")
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhasePending {
		t.Fatalf("phase = %q, want %q -- a walk that genuinely failed faults the volume "+
			"rather than being absorbed as a budget expiry",
			got.Status.Phase, v1alpha1.VolumePhasePending)
	}
	condition := volumeReadyCondition(t, got)
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != ReasonFilesystemError {
		t.Fatalf("Ready condition = %+v, want False/%s -- %s would mean the failure was "+
			"mistaken for a slice that merely ran out of budget",
			condition, ReasonFilesystemError, ReasonStamping)
	}
	if got.Status.StampCursor != "a/b" {
		t.Fatalf("stampCursor = %q, want the seeded %q untouched -- a failed slice "+
			"reports no progress, so there is nothing to advance to",
			got.Status.StampCursor, "a/b")
	}
}

// TestAStampingVolumeDoesNotBlockAnotherVolumesReconcile is the real assertion for
// time-boxing. The first volume's fake StampTree blocks until its context is
// cancelled, standing in for a walk that would run for hours; if provision bounds
// it by the pool's stampBudget, this single Reconcile still returns and a second
// volume can be reconciled to Ready by the same worker.
func TestAStampingVolumeDoesNotBlockAnotherVolumesReconcile(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "no-block", 10800, 10899)

	stallingPath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-no-block-stalling"))
	stalling := createVolume(t, newAdoptedVolume("pvc-env-no-block-stalling", nodeName, poolName, stallingPath, 1<<30))

	otherPath := filepath.Join(poolRoot, "pvc-env-no-block-other")
	other := createVolume(t, newVolume("pvc-env-no-block-other", nodeName, poolName, otherPath, 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.stampTreeBlocks = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	type outcome struct {
		result reconcile.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := r.Reconcile(envtestCtx, reconcile.Request{
			NamespacedName: client.ObjectKey{Name: stalling.Name},
		})
		done <- outcome{result, err}
	}()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("Reconcile(%s): %v", stalling.Name, got.err)
		}
		if got.result.RequeueAfter != StampSliceRequeue {
			t.Fatalf("result = %+v, want RequeueAfter: %v -- the walk did not complete "+
				"within its budget", got.result, StampSliceRequeue)
		}
	case <-time.After(3 * DefaultStampBudget):
		t.Fatalf("Reconcile(%s) did not return within %s; an adoption walk that never "+
			"yields inside a single Reconcile call blocks every other volume on this "+
			"node under MaxConcurrentReconciles: 1, including CreateVolume convergence "+
			"for new native volumes", stalling.Name, 3*DefaultStampBudget)
	}

	if got := getVolume(t, stalling.Name); got.Status.Phase != v1alpha1.VolumePhaseStamping {
		t.Fatalf("stalling volume phase = %q, want %q -- its walk's context expired "+
			"before the walk finished", got.Status.Phase, v1alpha1.VolumePhaseStamping)
	}

	// The same worker that was stuck on the stalling volume must now be
	// free to reconcile this one -- exactly what MaxConcurrentReconciles:
	// 1 gives you once Reconcile(stalling) has returned.
	otherResult := reconcileVolume(t, r, other.Name)
	if otherResult.RequeueAfter == 0 {
		t.Fatal("RequeueAfter is zero for the second volume")
	}
	gotOther := getVolume(t, other.Name)
	if gotOther.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("other volume phase = %q, want Ready -- it must reconcile normally once "+
			"the stalling volume's Reconcile call has returned", gotOther.Status.Phase)
	}
}

// TestAStampingVolumeHonoursThePoolsConfiguredStampBudget is the discriminator the
// test above cannot be: provisionFixture's pool names no adoption block, so its
// budget and DefaultStampBudget are the same 5s by construction. This one sets an
// explicit stampBudgetSeconds: 1 and measures how long a non-yielding slice takes.
func TestAStampingVolumeHonoursThePoolsConfiguredStampBudget(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "budget-honoured", 11300, 11399)

	var pool v1alpha1.LocalVolumePool
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: poolName}, &pool); err != nil {
		t.Fatalf("get pool %s: %v", poolName, err)
	}
	pool.Spec.Adoption = &v1alpha1.AdoptionPolicy{StampBudgetSeconds: 1}
	if err := envClient.Update(envtestCtx, &pool); err != nil {
		t.Fatalf("configuring stampBudgetSeconds: 1 on pool %s: %v", poolName, err)
	}

	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-budget-honoured"))
	volume := createVolume(t, newAdoptedVolume(
		"pvc-env-budget-honoured", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	fs.stampTreeBlocks = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	start := time.Now()
	result := reconcileVolume(t, r, volume.Name)
	elapsed := time.Since(start)

	if result.RequeueAfter != StampSliceRequeue {
		t.Fatalf("result = %+v, want RequeueAfter: %v -- the walk did not complete "+
			"within its configured budget", result, StampSliceRequeue)
	}

	// 2s: comfortably above the ~1s a correctly wired budget takes, and
	// comfortably below the 5s DefaultStampBudget an implementation that
	// ignored the pool's configured value would fall back to.
	const wantUnder = 2 * time.Second
	if elapsed >= wantUnder {
		t.Fatalf("Reconcile(%s) took %s, want under %s (DefaultStampBudget is %s) -- this "+
			"pool's stampBudgetSeconds: 1 must reach provision's context.WithTimeout, or the "+
			"field is inert and every pool silently gets the 5s default regardless of what "+
			"an operator configured", volume.Name, elapsed, wantUnder, DefaultStampBudget)
	}

	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseStamping {
		t.Fatalf("stalling volume phase = %q, want %q -- its walk's context expired "+
			"before the walk finished", got.Status.Phase, v1alpha1.VolumePhaseStamping)
	}
}

// DefaultStampInodesPerSecond and the CRD's own default are two independent
// statements of one value: stampRate defaults in-memory nil Adoption blocks from
// the constant, while the apiserver defaults stored objects from the marker. If
// they diverge, pools created either side resolve differently and nothing reports
// it. This reads the GENERATED CRD, which is what the apiserver receives.
func TestDefaultStampInodesPerSecondMatchesTheCRDDefault(t *testing.T) {
	const crd = "../../../config/crd/bases/localvolume.k8s.maxf.dev_localvolumepools.yaml"

	raw, err := os.ReadFile(crd)
	if err != nil {
		t.Fatalf("reading %s: %v", crd, err)
	}

	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									Adoption struct {
										Properties struct {
											StampInodesPerSecond struct {
												Default int32 `json:"default"`
											} `json:"stampInodesPerSecond"`
										} `json:"properties"`
									} `json:"adoption"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", crd, err)
	}
	if len(doc.Spec.Versions) == 0 {
		t.Fatalf("%s: spec.versions is empty", crd)
	}

	got := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.Adoption.
		Properties.StampInodesPerSecond.Default
	if got != DefaultStampInodesPerSecond {
		t.Fatalf("CRD default for spec.adoption.stampInodesPerSecond = %d, want "+
			"DefaultStampInodesPerSecond %d; a pool created before this divergence "+
			"resolves differently from one created after", got, DefaultStampInodesPerSecond)
	}
}

// The companion for the other half of AdoptionPolicy: DefaultStampBudget and the
// CRD's own default are two independent statements of the same value, in exactly
// the same shape. Nothing else in this suite pins them together.
func TestDefaultStampBudgetMatchesTheCRDDefault(t *testing.T) {
	const crd = "../../../config/crd/bases/localvolume.k8s.maxf.dev_localvolumepools.yaml"

	raw, err := os.ReadFile(crd)
	if err != nil {
		t.Fatalf("reading %s: %v", crd, err)
	}

	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									Adoption struct {
										Properties struct {
											StampBudgetSeconds struct {
												Default int32 `json:"default"`
											} `json:"stampBudgetSeconds"`
										} `json:"properties"`
									} `json:"adoption"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", crd, err)
	}
	if len(doc.Spec.Versions) == 0 {
		t.Fatalf("%s: spec.versions is empty", crd)
	}

	got := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.Adoption.
		Properties.StampBudgetSeconds.Default
	want := time.Duration(got) * time.Second
	if want != DefaultStampBudget {
		t.Fatalf("CRD default for spec.adoption.stampBudgetSeconds = %ds, want "+
			"DefaultStampBudget %s; a pool created before this divergence resolves "+
			"differently from one created after", got, DefaultStampBudget)
	}
}

// maxStampBudgetSeconds names the ceiling so an operator is never told to raise a
// field the apiserver will reject. If it drifts from the CRD's own maximum, the
// message lies in one direction or the other.
func TestMaxStampBudgetSecondsMatchesTheCRDMaximum(t *testing.T) {
	const crd = "../../../config/crd/bases/localvolume.k8s.maxf.dev_localvolumepools.yaml"

	raw, err := os.ReadFile(crd)
	if err != nil {
		t.Fatalf("reading %s: %v", crd, err)
	}

	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									Adoption struct {
										Properties struct {
											StampBudgetSeconds struct {
												Maximum int32 `json:"maximum"`
											} `json:"stampBudgetSeconds"`
										} `json:"properties"`
									} `json:"adoption"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", crd, err)
	}
	if len(doc.Spec.Versions) == 0 {
		t.Fatalf("%s: spec.versions is empty", crd)
	}

	got := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.Adoption.
		Properties.StampBudgetSeconds.Maximum
	if got != maxStampBudgetSeconds {
		t.Fatalf("CRD maximum for spec.adoption.stampBudgetSeconds = %d, want "+
			"maxStampBudgetSeconds %d; stampStalled's message would name the wrong "+
			"ceiling", got, maxStampBudgetSeconds)
	}
}

// The discriminator the constant-vs-CRD test cannot be: that one says nothing about
// whether stampRate actually consults the constant. A nil Adoption must resolve to
// the default throttle, never to unthrottled — nil is the common case, since a
// default inside an absent optional struct is never applied by the apiserver.
func TestStampRateDefaultsWhenAdoptionIsNil(t *testing.T) {
	pool := &v1alpha1.LocalVolumePool{}
	if got := stampRate(pool); got != DefaultStampInodesPerSecond {
		t.Fatalf("stampRate(nil Adoption) = %d, want DefaultStampInodesPerSecond %d",
			got, DefaultStampInodesPerSecond)
	}
}

// TestStampRateHonoursAnExplicitValue is TestStampRateDefaultsWhenAdoptionIsNil's
// companion: an explicit stampInodesPerSecond, including an explicit 0
// (unthrottled), must be preserved verbatim rather than re-defaulted.
func TestStampRateHonoursAnExplicitValue(t *testing.T) {
	pool := &v1alpha1.LocalVolumePool{
		Spec: v1alpha1.LocalVolumePoolSpec{
			Adoption: &v1alpha1.AdoptionPolicy{StampInodesPerSecond: 42},
		},
	}
	if got := stampRate(pool); got != 42 {
		t.Fatalf("stampRate(explicit 42) = %d, want 42", got)
	}

	unthrottled := &v1alpha1.LocalVolumePool{
		Spec: v1alpha1.LocalVolumePoolSpec{
			Adoption: &v1alpha1.AdoptionPolicy{StampInodesPerSecond: 0},
		},
	}
	if got := stampRate(unthrottled); got != 0 {
		t.Fatalf("stampRate(explicit 0) = %d, want 0 -- an explicit zero means "+
			"unthrottled and must not be re-defaulted", got)
	}
}

// stampBudget's discriminator, in the same shape as stampRate's — except zero is
// not a legal explicit choice here, so a third case exists: a present block that
// predates this field. Read-time structural defaulting backfills it through a
// running apiserver, but stampBudget must not depend on that, since nothing here
// can prove which apiserver decoded the pool.
func TestStampBudgetResolvesANilAdoptionBlockToTheDefault(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pool    v1alpha1.LocalVolumePool
		want    time.Duration
		catches string
	}{
		{
			name: "nil adoption block",
			pool: v1alpha1.LocalVolumePool{},
			want: DefaultStampBudget,
			catches: "reading a nil block as the zero value, which would give " +
				"every pool that never mentions adoption a ZERO budget -- a walk " +
				"context that is already expired, so no slice ever stamps anything " +
				"and every adopted volume stalls forever",
		},
		{
			name: "explicit value is honoured",
			pool: v1alpha1.LocalVolumePool{Spec: v1alpha1.LocalVolumePoolSpec{
				Adoption: &v1alpha1.AdoptionPolicy{StampBudgetSeconds: 30},
			}},
			want:    30 * time.Second,
			catches: "an implementation that always returns the default",
		},
		{
			name: "a present block with an unset budget still defaults",
			pool: v1alpha1.LocalVolumePool{Spec: v1alpha1.LocalVolumePoolSpec{
				Adoption: &v1alpha1.AdoptionPolicy{StampInodesPerSecond: 500},
			}},
			want: DefaultStampBudget,
			catches: "the case an object written before this field existed can " +
				"produce: the block is present, the field is absent, and this " +
				"resolver must not assume some earlier apiserver read already " +
				"back-filled it",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stampBudget(&tc.pool); got != tc.want {
				t.Errorf("got %v, want %v (catches: %s)", got, tc.want, tc.catches)
			}
		})
	}
}

// Recreating a missing adopted directory before Ready would let a resumed walk
// report near-zero usage for a tree it never inspected.
func TestAnAdoptedVolumeWithNoDirectoryFailsBeforeItIsReady(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-gone", 11000, 11099)

	// The legacy directory shape: not derivable from the pool root
	// and the CR name, and never created here -- this models upstream's
	// own rm -rf running against a volume mid-adoption.
	volumePath := filepath.Join(poolRoot, "pvc-env-adopt-gone_default_legacy-app")
	volume := createVolume(t, newAdoptedVolume(
		"pvc-env-adopt-gone", nodeName, poolName, volumePath, 1<<30))

	volume.Status.ProjectID = 11050
	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	volume.Status.StampCursor = "customer-data/orders.csv"
	volume.Status.VisitedInodes = 41200
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the mid-stamp status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v, want 0: VolumeDataMissing is terminal and wants a "+
			"human, not a retry", result.RequeueAfter)
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed -- an adopted volume's directory IS its data, so a "+
			"missing one is never the create-it case (condition: %+v)",
			got.Status.Phase, volumeReadyCondition(t, got))
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Status != metav1.ConditionFalse || condition.Reason != ReasonVolumeDataMissing {
		t.Fatalf("Ready condition = %+v, want False/%s", condition, ReasonVolumeDataMissing)
	}

	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("os.Stat(%s) = %v; the directory was recreated. Reporting the fault and "+
			"creating an empty directory anyway is the failure this check exists to prevent: "+
			"the workload gets a volume that mounts and is empty", volumePath, err)
	}
	if calls := fs.stampTreeCalls(); len(calls) != 0 {
		t.Errorf("StampTree ran %d time(s) on a directory that does not exist; the walk must "+
			"never be reached, or it fast-forwards past a cursor that no longer exists, finds "+
			"nothing, and reports the volume complete", len(calls))
	}

	event := requireWarningEvent(t, r, ReasonVolumeDataMissing)
	if !strings.Contains(event, volumePath) {
		t.Errorf("the event does not name the missing directory: %q", event)
	}
}

// The second half of the fast-forward finding: no slice is guaranteed to make
// progress. StampTree fast-forwards past every entry at or before the cursor before
// the throttle applies, so once the tree ahead is large enough that the
// fast-forward alone exhausts the budget, every later slice does the same.
func TestAStalledStampSliceIsReportedRatherThanRequeued(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-stall", 11100, 11199)

	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-stall"))
	volume := createVolume(t, newAdoptedVolume(
		"pvc-env-adopt-stall", nodeName, poolName, volumePath, 1<<30))

	const cursor = "customer-data/2019/q3/orders.csv"
	volume.Status.ProjectID = 11150
	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	volume.Status.StampCursor = cursor
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the mid-stamp status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	// The shape a real stalled slice returns: the cursor it was given,
	// nothing stamped, and a large number of entries traversed getting
	// there.
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 0, InodesVisited: 4_812_004, Cursor: cursor, Completed: false},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter == StampSliceRequeue {
		t.Fatalf("RequeueAfter = %v: the reconciler requeued straight back into a slice that "+
			"cannot advance, which is an endless loop that reports itself as progress",
			result.RequeueAfter)
	}
	if result.RequeueAfter != r.resyncPeriod() {
		t.Errorf("RequeueAfter = %v, want the resync period %v -- the stall can clear on its "+
			"own if the tree ahead of the cursor shrinks, so it must still be retried",
			result.RequeueAfter, r.resyncPeriod())
	}

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseStamping {
		t.Errorf("phase = %q, want Stamping: the walk really is in progress and its cursor "+
			"really is where status says", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Status != metav1.ConditionFalse || condition.Reason != ReasonStampStalled {
		t.Fatalf("Ready condition = %+v, want False/%s", condition, ReasonStampStalled)
	}
	if got.Status.StampCursor != cursor {
		t.Errorf("stampCursor = %q, want it left at %q", got.Status.StampCursor, cursor)
	}

	// This fixture's pool names no adoption block, so stampBudget resolves to the 5s
	// default — distinct from the 60s resync period, which is also a Duration in
	// scope where the message is built. Asserting the exact positional phrases is
	// what would catch stampStalled quoting the wrong one.
	event := requireWarningEvent(t, r, ReasonStampStalled)
	for _, want := range []string{
		cursor, "4812004", poolName,
		"no progress in 5s:",
		"raise spec.adoption.stampBudgetSeconds on pool",
		"which is currently 5s (maximum 30s)",
	} {
		if !strings.Contains(event, want) {
			t.Errorf("the event does not carry %q, so an operator cannot tell a merely enormous "+
				"tree from an unreachable cursor, or find the field, pool and budget that "+
				"clears the stall: %q", want, event)
		}
	}
}

// The discriminating companion to the test above, and the reason the stall
// predicate is the CURSOR rather than InodesStamped == 0. StampTree deliberately
// skips symlinks, FIFOs, sockets and device nodes, advancing the cursor past each
// without stamping it, so a slice landing entirely inside such a run stamps zero
// inodes while making real progress.
func TestASliceThatStampsNothingButAdvancesIsNotAStall(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "adopt-skips", 11200, 11299)

	volumePath := adoptedDir(t, filepath.Join(poolRoot, "pvc-env-adopt-skips"))
	volume := createVolume(t, newAdoptedVolume(
		"pvc-env-adopt-skips", nodeName, poolName, volumePath, 1<<30))

	volume.Status.ProjectID = 11250
	volume.Status.Phase = v1alpha1.VolumePhaseStamping
	volume.Status.StampCursor = "sockets/app-0001.sock"
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the mid-stamp status: %v", err)
	}

	fs := newFakeVolumeFilesystem()
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 0, InodesVisited: 5000, Cursor: "sockets/app-5000.sock", Completed: false},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != StampSliceRequeue {
		t.Fatalf("RequeueAfter = %v, want %v: this slice advanced its cursor by 5000 skipped "+
			"entries, which is progress -- treating zero stamped inodes as a stall faults a "+
			"volume that is converging", result.RequeueAfter, StampSliceRequeue)
	}

	got := getVolume(t, volume.Name)
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonStamping {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonStamping)
	}
	if got.Status.StampCursor != "sockets/app-5000.sock" {
		t.Errorf("stampCursor = %q, want the advanced value", got.Status.StampCursor)
	}
}

// The node agent's enforcement invariant. Every fixture below sets
// fs.measureOnDisk, so the usage each decision is made from is measured off the
// real tree rather than typed into the fixture — a row named "the tree is over its
// request" that forgot its os.WriteFile calls then fails rather than passing
// vacuously.

// enforcementTreeBytes is one file's size in the fixtures below, and
// enforcementTreeFiles how many of them. 16 KiB total against a 4 KiB
// request is over by a factor of four -- far enough clear of the
// boundary that no rounding, no directory entry and no filesystem
// difference can put the fixture on the wrong side of the comparison.
const (
	enforcementTreeBytes = 1024
	enforcementTreeFiles = 16

	// overRequest is deliberately smaller than the tree above and deliberately NOT
	// a multiple of the block size. 10000 is what a PVC asking for "10k" resolves
	// to, and that decimal-suffix class is the whole population this suite was
	// blind to: every other fixture used block-aligned Mi/Gi quantities, so
	// alreadyInForce held here while being permanently false in production.
	overRequest = 10000

	// fitsRequest is a megabyte against the same 16 KiB tree, and is
	// kept ALIGNED on purpose so the suite covers both classes. A
	// rounding bug that only bit unaligned requests and one that only
	// bit aligned ones would otherwise be indistinguishable here.
	fitsRequest = 1 << 20
)

// appliedFor is what status.appliedQuotaBytes reports once a request has been
// applied, which is NOT the request: applyUsage reads the limit back off the
// kernel, which holds it rounded up to a whole filesystem block. Asserting the raw
// request would be asserting a number no kernel ever holds.
func appliedFor(request int64) int64 { return int64(roundUpToBlock(uint64(request))) }

// adoptedTree creates the adopted volume's existing tree AND fills it with real
// files. adoptedDir alone is not enough here: the invariant is decided from what
// ReadUsage reports, and an empty directory is a volume that uses nothing, which is
// precisely the state no enforcement rule refuses.
func adoptedTree(t *testing.T, path string, files, bytesEach int) string {
	t.Helper()
	adoptedDir(t, path)
	blob := make([]byte, bytesEach)
	for i := 0; i < files; i++ {
		name := filepath.Join(path, fmt.Sprintf("tenant-data-%03d", i))
		if err := os.WriteFile(name, blob, 0o600); err != nil {
			t.Fatalf("writing the adopted tree's contents at %s: %v", name, err)
		}
	}
	return path
}

// treeBytes is what adoptedTree(files, bytesEach) leaves on disk, as the
// fake measures it: file contents only, since directories contribute an
// entry but no apparent size.
func treeBytes(files, bytesEach int) int64 { return int64(files * bytesEach) }

// labelVolume sets a label on the stored object, the way an operator's
// `kubectl label` would.
func labelVolume(t *testing.T, name, key, value string) {
	t.Helper()
	volume := getVolume(t, name)
	if volume.Labels == nil {
		volume.Labels = map[string]string{}
	}
	volume.Labels[key] = value
	if err := envClient.Update(envtestCtx, &volume); err != nil {
		t.Fatalf("labelling %s with %s=%s: %v", name, key, value, err)
	}
}

// setRequestedBytes rewrites spec.requestedBytes on the stored object.
// The field is mutable -- expansion works by changing it -- and nothing
// forbids the SHRINK direction, which is what makes
// TestShrinkingTheRequestBelowUsageIsRefusedAfterForce a reachable
// scenario rather than a hypothetical one.
func setRequestedBytes(t *testing.T, name string, bytes int64) {
	t.Helper()
	volume := getVolume(t, name)
	volume.Spec.RequestedBytes = bytes
	if err := envClient.Update(envtestCtx, &volume); err != nil {
		t.Fatalf("setting requestedBytes on %s to %d: %v", name, bytes, err)
	}
}

// The EDQUOT-mid-walk hazard. The tree here is comfortably within its request, so
// the usage rule has nothing to say and the only thing that can refuse is the
// incomplete walk — which is the point: a half-stamped project reports only the
// inodes the walk has reached, so it looks small however large it is, and applying
// bhard on that reading EDQUOTs the walk through the rest of the tree.
func TestAdoptedEnforceIsNotAppliedWhileStamping(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-stamping", 11400, 11499)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-stamping"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := createVolume(t, newAdoptedVolume("pvc-enf-stamping", nodeName, poolName, path, fitsRequest))

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 4, Cursor: "tenant-data-003", Completed: false},
	}
	recorder := record.NewFakeRecorder(8)
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	r.Recorder = recorder
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseStamping {
		t.Fatalf("phase = %q, want %q", got.Status.Phase, v1alpha1.VolumePhaseStamping)
	}
	if got.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("appliedQuotaBytes = %d, want 0: usage measured mid-walk is INCOMPLETE by "+
			"definition, and an enforcement decision must not be driven from it -- this "+
			"tree fits its request only because the walk has not reached the rest of it yet",
			got.Status.AppliedQuotaBytes)
	}

	// The fixture is honest about the direction it is testing: this tree
	// really does fit, so nothing but the incomplete walk could have
	// refused. Without this the row would pass for the wrong reason if a
	// later edit made it exceed.
	if want := treeBytes(enforcementTreeFiles, enforcementTreeBytes); got.Status.UsedBytes != want ||
		got.Status.UsedBytes >= fitsRequest {
		t.Fatalf("usedBytes = %d, want %d and comfortably under the %d request -- this row "+
			"must be refused by the STAMPING rule, not by the usage rule",
			got.Status.UsedBytes, want, int64(fitsRequest))
	}

	// A Stamping volume reports Stamping. The refusal is not news while
	// the walk is running -- it is what the walk MEANS -- and
	// ReasonStamping already carries the usage caveat.
	condition := volumeReadyCondition(t, got)
	if condition == nil || condition.Reason != ReasonStamping {
		t.Fatalf("Ready condition = %+v, want reason %s while the walk is incomplete",
			condition, ReasonStamping)
	}

	// And NO Warning, which is the only observable job the `&& stampComplete` guard
	// on the condition branch has: without it a large adopted volume emits one
	// EnforcementRefused Warning per slice for the whole walk, describing a decision
	// that has not been taken yet and will likely go the other way.
	if drainedEventsContain(recorder, ReasonEnforcementRefused) {
		t.Fatalf("a %s Warning fired mid-walk. The decision has not been taken yet: usage "+
			"is incomplete, ReasonStamping already carries that caveat, and one such event "+
			"per slice for the length of the walk is noise about a refusal that will "+
			"probably not happen", ReasonEnforcementRefused)
	}
}

// TestAdoptedEnforceIsNotAppliedWhenUsageExceeds is the rule in its
// plainest form: a finished walk over a tree that genuinely holds more
// than spec.requestedBytes.
func TestAdoptedEnforceIsNotAppliedWhenUsageExceeds(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-exceeds", 11500, 11599)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-exceeds"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := createVolume(t, newAdoptedVolume("pvc-enf-exceeds", nodeName, poolName, path, overRequest))

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	recorder := record.NewFakeRecorder(8)
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	r.Recorder = recorder

	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)

	// The fixture's own premise, asserted before anything downstream of
	// it: these bytes are really on disk and they really are over.
	if want := treeBytes(enforcementTreeFiles, enforcementTreeBytes); got.Status.UsedBytes != want {
		t.Fatalf("usedBytes = %d, want %d measured off the real tree -- if this reads ~0 the "+
			"fixture never wrote its files and every assertion below is vacuous",
			got.Status.UsedBytes, want)
	}
	if got.Status.UsedBytes <= overRequest {
		t.Fatalf("usedBytes = %d does not exceed the %d request; this row cannot test a "+
			"refusal", got.Status.UsedBytes, int64(overRequest))
	}

	if got.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("appliedQuotaBytes = %d, want 0: applying bhard=%d to a project already "+
			"holding %d bytes is ENOSPC on a tenant's live data",
			got.Status.AppliedQuotaBytes, appliedFor(overRequest), got.Status.UsedBytes)
	}
	if got.Status.AppliedInodeLimit != 0 {
		t.Fatalf("appliedInodeLimit = %d, want 0: a refusal zeroes BOTH axes, or the volume "+
			"is still enforced on the one nobody looked at", got.Status.AppliedInodeLimit)
	}

	// Ready, and Ready=TRUE. The CSI paths gate on status.phase and read this
	// condition only to quote its reason, so False would not stop a mount — it would
	// instead hang every `kubectl wait --for=condition=Ready` on a volume serving
	// reads and writes perfectly well. This assertion is the only thing pinning it.
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready: the walk finished and the accounting is correct; "+
			"only the LIMIT was withheld", got.Status.Phase)
	}
	condition := volumeReadyCondition(t, got)
	if condition == nil || condition.Status != metav1.ConditionTrue ||
		condition.Reason != ReasonEnforcementRefused {
		t.Fatalf("Ready condition = %+v, want True/%s", condition, ReasonEnforcementRefused)
	}
	if !strings.Contains(condition.Message, "NOT applied") {
		t.Errorf("condition message = %q, want it to say the limit was not applied",
			condition.Message)
	}

	// A Warning event too. The condition alone is invisible to an
	// operator not already looking at this object, and a volume silently
	// running unenforced is exactly what the burn-down exists to
	// surface.
	if !drainedEventsContain(recorder, ReasonEnforcementRefused) {
		t.Fatalf("no Warning event carrying reason %s was recorded", ReasonEnforcementRefused)
	}

	// The guard and the work list must select the same volume. This is
	// the observable half of Evaluate's operand-for-operand equivalence
	// with applyUsage; TestEvaluateAgreesWithApplyUsageOnExceedsRequest
	// pins the predicates themselves.
	if !got.Status.ExceedsRequest {
		t.Errorf("exceedsRequest = false on a volume the guard just refused; the burn-down " +
			"work list and the guard have desynchronised")
	}
	if got.Labels[LabelExceedsRequest] != "true" {
		t.Errorf("%s = %q, want \"true\" -- a refused volume must appear in the operator's "+
			"work list", LabelExceedsRequest, got.Labels[LabelExceedsRequest])
	}
}

// TestAdoptedEnforceIsAppliedWhenUsageFits is the negative control, and
// it is stated as one: it passes with the invariant deleted, by design.
// Its job is to prove the rule does not OVER-refuse -- a guard that
// refused everything would satisfy every other row in this section.
func TestAdoptedEnforceIsAppliedWhenUsageFits(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-fits", 11600, 11699)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-fits"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := createVolume(t, newAdoptedVolume("pvc-enf-fits", nodeName, poolName, path, fitsRequest))

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.AppliedQuotaBytes != appliedFor(fitsRequest) {
		t.Fatalf("appliedQuotaBytes = %d, want %d: this tree holds %d bytes, which fits, so "+
			"there is nothing to refuse", got.Status.AppliedQuotaBytes, appliedFor(fitsRequest),
			got.Status.UsedBytes)
	}
	if got.Status.AppliedInodeLimit != got.Status.InodeLimit {
		t.Errorf("appliedInodeLimit = %d, want the rating %d",
			got.Status.AppliedInodeLimit, got.Status.InodeLimit)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonProvisioned {
		t.Fatalf("Ready condition = %+v, want reason %s on a volume that was actually "+
			"enforced", condition, ReasonProvisioned)
	}
}

// TestAdoptedEnforceIsAppliedWithForce: the operator's documented,
// data-affecting override.
func TestAdoptedEnforceIsAppliedWithForce(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-force", 11700, 11799)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-force"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-force", nodeName, poolName, path, overRequest)
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.UsedBytes <= overRequest {
		t.Fatalf("usedBytes = %d does not exceed the %d request, so nothing here needed "+
			"forcing and this row proves nothing", got.Status.UsedBytes, int64(overRequest))
	}
	if got.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("appliedQuotaBytes = %d, want %d: %s=%s is the operator's explicit, "+
			"documented decision to accept ENOSPC on this volume",
			got.Status.AppliedQuotaBytes, appliedFor(overRequest),
			enforcement.Label, enforcement.PolicyForce)
	}
}

// Force can override a known shortfall, not an incomplete stamping walk.
func TestForceDoesNotOverrideAnIncompleteWalk(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-force-walk", 12500, 12599)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-force-walk"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-force-walk", nodeName, poolName, path, fitsRequest)
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	// Two incomplete slices with DIFFERENT cursors, then a complete one.
	// Distinct cursors matter: a slice handing back the cursor it was
	// given is provision's stall shape, which returns before ApplyLimits
	// and would route this test past the decision it is about.
	fs.stampTreeResults = []*StampProgress{
		{InodesStamped: 4, InodesVisited: 4, Cursor: "tenant-data-003", Completed: false},
		{InodesStamped: 4, InodesVisited: 8, Cursor: "tenant-data-007", Completed: false},
		{InodesStamped: 8, InodesVisited: 16, Cursor: "", Completed: true},
	}
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	for pass := 1; pass <= 2; pass++ {
		reconcileVolume(t, r, volume.Name)
		got := getVolume(t, volume.Name)

		if got.Status.Phase != v1alpha1.VolumePhaseStamping {
			t.Fatalf("pass %d: phase = %q, want %q -- this fixture must still be MID-WALK "+
				"or it is not testing anything", pass, got.Status.Phase,
				v1alpha1.VolumePhaseStamping)
		}
		if got.Status.UsedBytes <= 0 || got.Status.UsedBytes > fitsRequest {
			t.Fatalf("pass %d: usedBytes = %d, want a real measurement inside the %d request. "+
				"Zero means the tree never reached the disk and every assertion below is "+
				"vacuous; over the request means the refusal could be the usage comparison "+
				"rather than the walk-complete gate", pass, got.Status.UsedBytes,
				int64(fitsRequest))
		}
		if got.Status.AppliedQuotaBytes != 0 {
			t.Fatalf("pass %d: appliedQuotaBytes = %d, want 0. A bhard applied mid-walk sits "+
				"above accounted usage that is ~0 by construction, and the remaining slices "+
				"stamp the tenant's real usage straight past it -- silently, because the "+
				"walk's own chown path is exempt from the limit it is breaching",
				pass, got.Status.AppliedQuotaBytes)
		}
		if got.Status.AppliedInodeLimit != 0 {
			t.Fatalf("pass %d: appliedInodeLimit = %d, want 0 -- the inode axis is applied "+
				"from the same decision and must be refused with it",
				pass, got.Status.AppliedInodeLimit)
		}
		if got.Labels[enforcement.Label] != string(enforcement.PolicyForce) {
			t.Fatalf("pass %d: %s = %q, want %q still set. A refusal must never consume the "+
				"override: consumed here it authorises nothing, records nothing, and leaves "+
				"the operator with no way to withdraw a decision the object no longer shows "+
				"was taken", pass, enforcement.Label, got.Labels[enforcement.Label],
				enforcement.PolicyForce)
		}
	}

	// Passes 3 and 4: the walk completes and the wait ends.
	reconcileVolume(t, r, volume.Name)
	done := getVolume(t, volume.Name)
	if done.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("pass 3: phase = %q, want Ready -- the third slice reports Completed",
			done.Status.Phase)
	}
	if done.Status.AppliedQuotaBytes != appliedFor(fitsRequest) {
		t.Fatalf("pass 3: appliedQuotaBytes = %d, want %d. The walk is complete and usage "+
			"fits, so this volume is enforceable on its own merits and the refusal above "+
			"was a wait, not a dead end", done.Status.AppliedQuotaBytes, appliedFor(fitsRequest))
	}
	if _, present := done.Labels[enforcement.Label]; present {
		t.Errorf("pass 3: %s survived the pass that applied the limit",
			enforcement.Label)
	}
}

// The second reconcile is where the assertion has to live. The FIRST pass is
// refused, which puts the exceeds-request label on the object, so the pass that
// consumes Force is one where that label ALREADY matches the status — the state in
// which syncLabels' previous shape returned before writing anything.
func TestForceIsClearedOnceTheLimitIsInForce(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-clear", 11800, 11899)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-clear"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := createVolume(t, newAdoptedVolume("pvc-enf-clear", nodeName, poolName, path, overRequest))

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// Pass 1: refused, and the work-list label goes on.
	reconcileVolume(t, r, volume.Name)
	afterRefusal := getVolume(t, volume.Name)
	if afterRefusal.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("pass 1: appliedQuotaBytes = %d, want 0", afterRefusal.Status.AppliedQuotaBytes)
	}
	if !afterRefusal.Status.ExceedsRequest || afterRefusal.Labels[LabelExceedsRequest] != "true" {
		t.Fatalf("pass 1 left exceedsRequest=%v label=%q; this fixture MUST reach pass 2 with "+
			"the exceeds label already matching the status, or it cannot discriminate the "+
			"early-return shape it exists to catch",
			afterRefusal.Status.ExceedsRequest, afterRefusal.Labels[LabelExceedsRequest])
	}

	// The operator reads the work list and overrides one volume.
	labelVolume(t, volume.Name, enforcement.Label, string(enforcement.PolicyForce))

	// Pass 2: the override is consumed, and must not survive it.
	reconcileVolume(t, r, volume.Name)
	got := getVolume(t, volume.Name)

	if got.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("pass 2: appliedQuotaBytes = %d, want %d -- Force did not take effect, so "+
			"there is no cleared label to assert on",
			got.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}
	if value, present := got.Labels[enforcement.Label]; present {
		t.Fatalf("pass 2: %s is still %q. Force is a one-shot override, not a standing "+
			"grant: left in place it silently authorises every LATER enforcement decision "+
			"on this volume, including a shrink of requestedBytes back under live usage "+
			"", enforcement.Label, value)
	}

	// Byte-identical exceeds behaviour: still exceeding, still labelled.
	if !got.Status.ExceedsRequest || got.Labels[LabelExceedsRequest] != "true" {
		t.Fatalf("pass 2: exceedsRequest=%v label=%q, want both still set -- forcing the "+
			"limit does not shrink the data", got.Status.ExceedsRequest,
			got.Labels[LabelExceedsRequest])
	}
}

// The non-oscillation proof, which a single-reconcile test cannot see. Without
// alreadyInForce the rule re-litigates its own decision every pass: usage is still
// over, the Force label is already consumed, so provision zeroes the limit it
// applied one reconcile ago and the volume flaps forever.
func TestAForcedLimitSurvivesTheNextReconcile(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-stable", 11900, 11999)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-stable"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-stable", nodeName, poolName, path, overRequest)
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// Pass 1 consumes the override and clears the label.
	reconcileVolume(t, r, volume.Name)
	first := getVolume(t, volume.Name)
	if first.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("pass 1: appliedQuotaBytes = %d, want %d",
			first.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}
	if _, present := first.Labels[enforcement.Label]; present {
		t.Fatalf("pass 1 did not clear %s, so passes 2 and 3 would still be forced and this "+
			"test would prove nothing about alreadyInForce", enforcement.Label)
	}

	// Passes 2 and 3 run with NO override and usage still over the
	// limit -- the exact state that must not re-open the decision.
	for pass := 2; pass <= 4; pass++ {
		reconcileVolume(t, r, volume.Name)
		got := getVolume(t, volume.Name)
		if got.Status.AppliedQuotaBytes != appliedFor(overRequest) {
			t.Fatalf("pass %d: appliedQuotaBytes = %d, want %d still in force. The limit is "+
				"already on the kernel; the rule governs RAISING enforcement, not "+
				"maintaining it, and re-litigating it here zeroes what the operator "+
				"deliberately applied", pass, got.Status.AppliedQuotaBytes,
				appliedFor(overRequest))
		}
		if got.Status.AppliedInodeLimit != got.Status.InodeLimit {
			t.Fatalf("pass %d: appliedInodeLimit = %d, want the rating %d still in force",
				pass, got.Status.AppliedInodeLimit, got.Status.InodeLimit)
		}
		if got.Status.UsedBytes <= overRequest {
			t.Fatalf("pass %d: usedBytes = %d no longer exceeds %d, so this pass was not "+
				"the state the test needs", pass, got.Status.UsedBytes, int64(overRequest))
		}
	}
}

// Pins both halves of "adopted only": a native volume is enforced without
// consulting the rule, and costs no extra syscall. The directory is deliberately
// over its request, which is the shape that would be REFUSED if the `adopted` guard
// were dropped — an empty native directory could not tell the difference.
func TestNativeEnforceIsUnaffected(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-native", 12000, 12099)

	// Created by the fixture rather than by provision: a native volume
	// whose directory already exists is what a resync over an
	// established volume looks like, and provision leaves an existing
	// directory alone.
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-native"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := createVolume(t, newVolume("pvc-enf-native", nodeName, poolName, path, overRequest))

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.UsedBytes <= overRequest {
		t.Fatalf("usedBytes = %d does not exceed the %d request; without that this row "+
			"cannot tell an adopted-only rule from an unscoped one",
			got.Status.UsedBytes, int64(overRequest))
	}
	if got.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("appliedQuotaBytes = %d, want %d: the rule is about ADOPTED trees this "+
			"driver inherited, and applying it to native volumes would leave every "+
			"over-request native volume permanently unenforced",
			got.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}

	// Exactly one ReadUsage per resync. The rule's second, pre-apply read is
	// the price of the guarantee on adopted volumes; charging it to every
	// native volume on every resync is a cost the native path must not
	// pay, and this is the assertion that keeps it honest. Counted on a
	// second pass, because allocating the project ID reads usage too.
	before := fs.readUsageCount()
	reconcileVolume(t, r, volume.Name)
	if calls := fs.readUsageCount() - before; calls != 1 {
		t.Fatalf("ReadUsage was called %d times on a NATIVE volume, want exactly 1 -- the "+
			"pre-apply read is adopted-and-enforcing only", calls)
	}
}

// Account mode zeroes both kernel limits and takes no extra read to do it. The tree
// is over its request on purpose: under a rule gated on provenance alone, every
// usage above zero would exceed the Account-mode {0, 0} limits and a healthy volume
// would report EnforcementRefused for a limit nobody asked to apply.
func TestAccountIsStillZeroed(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-account", 12100, 12199)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-account"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-account", nodeName, poolName, path, overRequest)
	volume.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	recorder := record.NewFakeRecorder(8)
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	r.Recorder = recorder

	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.AppliedQuotaBytes != 0 || got.Status.AppliedInodeLimit != 0 {
		t.Fatalf("applied limits = (%d, %d), want (0, 0) in Account mode",
			got.Status.AppliedQuotaBytes, got.Status.AppliedInodeLimit)
	}
	if got.Status.UsedBytes <= overRequest {
		t.Fatalf("usedBytes = %d does not exceed the %d request, so this row cannot tell a "+
			"quotaMode-gated rule from a provenance-only one",
			got.Status.UsedBytes, int64(overRequest))
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonProvisioned {
		t.Fatalf("Ready condition = %+v, want reason %s: an Account volume was never asked "+
			"to enforce anything, so there is nothing to refuse", condition, ReasonProvisioned)
	}
	if drainedEventsContain(recorder, ReasonEnforcementRefused) {
		t.Fatalf("an Account-mode volume recorded a %s Warning; nothing was refused",
			ReasonEnforcementRefused)
	}
	// Counted on a second pass, because allocating the project ID reads usage
	// too.
	before := fs.readUsageCount()
	reconcileVolume(t, r, volume.Name)
	if calls := fs.readUsageCount() - before; calls != 1 {
		t.Fatalf("ReadUsage was called %d times in Account mode, want exactly 1", calls)
	}
}

// What makes clearing the Force label safe. After a forced apply the label is gone,
// so the volume is back under the default rule; alreadyInForce keeps the limit it
// carries. Shrink the request and they no longer agree, so the smaller limit has to
// earn its way past Evaluate on the numbers, and it cannot.
func TestShrinkingTheRequestBelowUsageIsRefusedAfterForce(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-shrink", 12200, 12299)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-shrink"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-shrink", nodeName, poolName, path, overRequest)
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)
	forced := getVolume(t, volume.Name)
	if forced.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("the forced pass applied %d, want %d",
			forced.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}
	if _, present := forced.Labels[enforcement.Label]; present {
		t.Fatalf("the forced pass left %s in place; with the override still standing the "+
			"shrink below would be authorised by it and this test would prove nothing",
			enforcement.Label)
	}

	const shrunk = overRequest / 2
	setRequestedBytes(t, volume.Name, shrunk)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.AppliedQuotaBytes == appliedFor(shrunk) {
		t.Fatalf("appliedQuotaBytes = %d: the shrunk request was applied to a project "+
			"holding %d bytes. A Force consumed on an EARLIER request must not authorise a "+
			"later, smaller one -- that is the lingering authorisation this exists to "+
			"prevent", got.Status.AppliedQuotaBytes, got.Status.UsedBytes)
	}
	if got.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("appliedQuotaBytes = %d, want 0: a refusal zeroes both axes because "+
			"ApplyLimits runs unconditionally", got.Status.AppliedQuotaBytes)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonEnforcementRefused {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonEnforcementRefused)
	}
}

// drainedEventsContain reports whether any event still queued on a fake
// recorder mentions reason, draining the channel as it goes.
func drainedEventsContain(recorder *record.FakeRecorder, reason string) bool {
	found := false
	for {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, reason) {
				found = true
			}
		default:
			return found
		}
	}
}

// The third of the three directions a request can move after a Force is consumed,
// and the one that must be ALLOWED: growing to cover live usage is the remedy the
// refusal message itself recommends, so a rule that refused it would leave an
// operator following its own advice stuck.
func TestGrowingTheRequestToCoverUsageIsAllowedAfterForce(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-grow", 12300, 12399)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-grow"),
		enforcementTreeFiles, enforcementTreeBytes)
	volume := newAdoptedVolume("pvc-enf-grow", nodeName, poolName, path, overRequest)
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	reconcileVolume(t, r, volume.Name)
	forced := getVolume(t, volume.Name)
	if forced.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("the forced pass applied %d, want %d",
			forced.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}
	if _, present := forced.Labels[enforcement.Label]; present {
		t.Fatalf("the forced pass left %s in place, so the grow below would be authorised "+
			"by the standing override rather than on its own merits", enforcement.Label)
	}

	// 40000 covers the 16384 bytes actually on disk, and is not a
	// multiple of 4096.
	const grown = 40000
	setRequestedBytes(t, volume.Name, grown)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.UsedBytes >= grown {
		t.Fatalf("usedBytes = %d is not under the grown request of %d, so this row is not "+
			"testing the allowed direction", got.Status.UsedBytes, int64(grown))
	}
	if got.Status.AppliedQuotaBytes != appliedFor(grown) {
		t.Fatalf("appliedQuotaBytes = %d, want %d: growing the request to cover live usage "+
			"is the remedy the refusal message itself recommends, and %s=%s automates it. "+
			"Refusing it would leave an operator following our own advice stuck",
			got.Status.AppliedQuotaBytes, appliedFor(grown),
			enforcement.Label, enforcement.PolicyGrowToActual)
	}
	if got.Status.ExceedsRequest {
		t.Errorf("exceedsRequest is still true after a grow that covers usage")
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonProvisioned {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonProvisioned)
	}
}

// Protects the operator's documented two-step — label first, flip quotaMode second
// — and is the only thing pinning the `blockLimit != 0` half of clearForce.
func TestAnUnconsumedForceLabelSurvivesAResync(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "enf-twostep", 12400, 12499)
	path := adoptedTree(t, filepath.Join(poolRoot, "pvc-enf-twostep"),
		enforcementTreeFiles, enforcementTreeBytes)

	// Step one of the operator's two-step: labelled, but still Account,
	// so this reconcile applies nothing and consumes nothing.
	volume := newAdoptedVolume("pvc-enf-twostep", nodeName, poolName, path, overRequest)
	volume.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	volume.Labels = map[string]string{enforcement.Label: string(enforcement.PolicyForce)}
	createVolume(t, volume)

	fs := newFakeVolumeFilesystem()
	fs.measureOnDisk = true
	r := envVolumeReconciler(t, nodeName, fs, poolFS)

	// The resync that lands in the gap between the two commands.
	reconcileVolume(t, r, volume.Name)

	afterResync := getVolume(t, volume.Name)
	if afterResync.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("appliedQuotaBytes = %d, want 0: the volume is still in Account mode, so "+
			"nothing was applied and there is no consumed override to clear",
			afterResync.Status.AppliedQuotaBytes)
	}
	if afterResync.Labels[enforcement.Label] != string(enforcement.PolicyForce) {
		t.Fatalf("%s = %q after a resync that applied NOTHING. The label is consumed by "+
			"applying the limit, not by looking at the volume: eating it here breaks the "+
			"documented two-step, because the operator's next command -- the one that flips "+
			"quotaMode -- would then arrive at a volume with no override and be refused on "+
			"the numbers", enforcement.Label, afterResync.Labels[enforcement.Label])
	}

	// Step two arrives and still works, which is the point.
	patched := getVolume(t, volume.Name)
	patched.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
	if err := envClient.Update(envtestCtx, &patched); err != nil {
		t.Fatalf("flipping quotaMode: %v", err)
	}
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.AppliedQuotaBytes != appliedFor(overRequest) {
		t.Fatalf("appliedQuotaBytes = %d, want %d: the override survived the resync, so the "+
			"transition must now succeed", got.Status.AppliedQuotaBytes, appliedFor(overRequest))
	}
	if _, present := got.Labels[enforcement.Label]; present {
		t.Errorf("%s survived the pass that actually consumed it", enforcement.Label)
	}
}

// setRetainedAt is the controller's mark (internal/controller/retained), written
// the way that package writes it: a status patch of one field, so the
// node's own status fields are untouched.
func setRetainedAt(t *testing.T, name string, at *metav1.Time) {
	t.Helper()
	var lv v1alpha1.LocalVolume
	if err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &lv); err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	original := lv.DeepCopy()
	lv.Status.RetainedAt = at
	if err := envClient.Status().Patch(envtestCtx, &lv, client.MergeFrom(original)); err != nil {
		t.Fatalf("patching retainedAt on %s: %v", name, err)
	}
}

// TestAMarkedVolumeReachesRetainedNotReady is the node half:
// while status.retainedAt is set, what would be Ready is Retained; when
// it is cleared, Ready returns. The wrong implementation is the one the
// tree has today -- Ready unconditionally at the completion site -- under
// which the controller's mark is overwritten within one resync.
func TestAMarkedVolumeReachesRetainedNotReady(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "retained", 12600, 12699)
	volumePath := filepath.Join(poolRoot, "pvc-env-retained")
	volume := createVolume(t, newVolume("pvc-env-retained", nodeName, poolName, volumePath, 1<<30))

	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)
	ready := getVolume(t, volume.Name)
	if ready.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("precondition: phase = %q, want Ready", ready.Status.Phase)
	}
	// Deleted, not merely left alone: fs.limits is persistent across
	// passes, so leaving the Ready pass's entry in place would make this
	// assertion pass even if the Retained pass called ApplyLimits zero
	// times -- pinning "the map still has the old value" rather than "the
	// pass that wrote Retained re-applied it".
	delete(fs.limits, ready.Status.ProjectID)

	now := metav1.Now()
	setRetainedAt(t, volume.Name, &now)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseRetained {
		t.Fatalf("phase = %q after the mark, want Retained", got.Status.Phase)
	}
	// The condition is health, the phase is state. Provisioned
	// and True, exactly as on Ready.
	if c := volumeReadyCondition(t, got); c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonProvisioned {
		t.Fatalf("Ready condition = %+v on a Retained volume, want True/%s", c, ReasonProvisioned)
	}
	// The "limits re-applied", pinned: the entry deleted above is
	// back, with the kernel again holding the volume's limits, after the
	// pass that wrote Retained.
	if limits := fs.limits[got.Status.ProjectID]; limits.BlockLimit != 1<<30 {
		t.Fatalf("limits[%d] = %+v after Retained, want BlockLimit %d re-applied",
			got.Status.ProjectID, limits, uint64(1<<30))
	}
	if got.Status.RetainedAt == nil {
		t.Fatalf("the node's full-object status write dropped retainedAt; it must carry the controller's field forward")
	}

	setRetainedAt(t, volume.Name, nil)
	reconcileVolume(t, r, volume.Name)
	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q after the clear, want Ready", got.Status.Phase)
	}
}

// Pins "Retained replaces Ready ONLY": the Failed short-circuit runs before
// provision, and a mark must not reach past it. It names two wrong implementations
// — the derivation moved to the top of Reconcile, and a stray derivation ADDED
// there while the correct one stays — the second because with a directory-absent
// fixture the VolumeDataMissing guard writes Phase back to Failed and masks the
// fall-through.
func TestAMarkedFailedVolumeStaysFailed(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "retained-failed", 12700, 12799)
	volumePath := filepath.Join(poolRoot, "pvc-env-retained-failed")
	volume := createVolume(t, newVolume("pvc-env-retained-failed", nodeName, poolName, volumePath, 1<<30))

	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatalf("creating %s: %v", volumePath, err)
	}
	fs := newFakeVolumeFilesystem()
	fs.stamps[volumePath] = 12750

	// Seeded Failed directly, not derived by reconciling: this test is
	// about what a SECOND pass over an already-Failed volume does, not
	// about how it got there.
	volume.Status.Phase = v1alpha1.VolumePhaseFailed
	volume.Status.ProjectID = 12750
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Failed status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	// This pass also adds the finalizer (a plain metadata Update, ahead of
	// the Failed check), so the resourceVersion snapshot taken below --
	// after this pass and after the mark -- reflects only what the MARKED
	// pass itself does.
	reconcileVolume(t, r, volume.Name)
	if got := getVolume(t, volume.Name); got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("precondition: phase = %q, want Failed", got.Status.Phase)
	}

	now := metav1.Now()
	setRetainedAt(t, volume.Name, &now)
	before := getVolume(t, volume.Name)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed to survive the mark", got.Status.Phase)
	}
	if got.ResourceVersion != before.ResourceVersion {
		t.Fatalf("resourceVersion changed (%s -> %s) on the marked pass; the Failed "+
			"short-circuit must perform NO write at all, and a phase that merely reads "+
			"Failed is not enough to prove it took", before.ResourceVersion, got.ResourceVersion)
	}
}

// A Native volume in phase Retained held its data by definition — the node writes
// Retained in place of Ready while the controller's status.retainedAt is set — so
// its directory vanishing is the loud case exactly as for Ready. Under a guard
// comparing against Ready alone it is recreated empty, stamped, and reaches
// Retained again with zero usage.
func TestARetainedVolumeWithNoDirectoryFailsRatherThanRecreating(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "retained-nodir", 12800, 12899)
	volumePath := filepath.Join(poolRoot, "pvc-env-retained-nodir")

	volume := createVolume(t, newVolume("pvc-env-retained-nodir", nodeName, poolName, volumePath, 1<<30))
	now := metav1.Now()
	volume.Status.Phase = v1alpha1.VolumePhaseRetained
	volume.Status.ProjectID = 12850
	volume.Status.AppliedMode = volumefs.ModeWorldWritable
	volume.Status.RetainedAt = &now
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Retained status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; VolumeDataMissing is terminal", result.RequeueAfter)
	}
	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonVolumeDataMissing {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonVolumeDataMissing)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("the volume directory was recreated (stat err = %v); an empty volume "+
			"handed to a workload that expects its data is worse than failing to mount",
			err)
	}
}

// A node recreated clean and given the old identity, made concrete: the reaper
// marked this volume Orphaned while its node was gone, and this agent on the fresh
// node is its first pass since. A Native volume in phase Orphaned held its data
// when the node was last seen, so its directory vanishing is the loud case exactly
// as for Ready and Retained.
func TestAnOrphanedVolumeWithNoDirectoryFailsRatherThanRecreating(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "orphaned-nodir", 12900, 12999)
	volumePath := filepath.Join(poolRoot, "pvc-env-orphaned-nodir")

	volume := createVolume(t, newVolume("pvc-env-orphaned-nodir", nodeName, poolName, volumePath, 1<<30))
	now := metav1.Now()
	volume.Status.Phase = v1alpha1.VolumePhaseOrphaned
	volume.Status.ProjectID = 12950
	volume.Status.AppliedMode = volumefs.ModeWorldWritable
	volume.Status.OrphanedAt = &now
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Orphaned status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, newFakeVolumeFilesystem(), poolFS)
	result := reconcileVolume(t, r, volume.Name)

	if result.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0; VolumeDataMissing is terminal", result.RequeueAfter)
	}
	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("phase = %q, want Failed", got.Status.Phase)
	}
	if condition := volumeReadyCondition(t, got); condition == nil ||
		condition.Reason != ReasonVolumeDataMissing {
		t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonVolumeDataMissing)
	}
	if _, err := os.Stat(volumePath); !os.IsNotExist(err) {
		t.Fatalf("the volume directory was recreated (stat err = %v); an empty volume "+
			"handed to a workload that expects its data is worse than failing to mount",
			err)
	}
	if got.Status.OrphanedAt == nil {
		t.Fatalf("orphanedAt was dropped by the node's status write; the agent carries " +
			"controller-owned fields forward")
	}
}

// TestAnOrphanedVolumeWhoseDirectorySurvivedReturnsToReady is the other
// half: the node came back WITH its disk. The agent's first pass over
// the Orphaned phase provisions normally, re-applies the limits, and
// writes Ready -- carrying orphanedAt forward for the reaper to clear.
func TestAnOrphanedVolumeWhoseDirectorySurvivedReturnsToReady(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "orphaned-back", 13000, 13099)
	volumePath := filepath.Join(poolRoot, "pvc-env-orphaned-back")
	volume := createVolume(t, newVolume("pvc-env-orphaned-back", nodeName, poolName, volumePath, 1<<30))

	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatalf("creating %s: %v", volumePath, err)
	}
	fs := newFakeVolumeFilesystem()
	fs.stamps[volumePath] = 13050

	now := metav1.Now()
	volume.Status.Phase = v1alpha1.VolumePhaseOrphaned
	volume.Status.ProjectID = 13050
	volume.Status.OrphanedAt = &now
	if err := envClient.Status().Update(envtestCtx, volume); err != nil {
		t.Fatalf("seeding the Orphaned status: %v", err)
	}

	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready re-derived from the filesystem", got.Status.Phase)
	}
	if got.Status.OrphanedAt == nil {
		t.Fatalf("orphanedAt was dropped; the reaper's clear is what nulls it, not the agent")
	}
}
