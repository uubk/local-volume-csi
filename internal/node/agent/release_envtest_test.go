// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// requireGone asserts the record finished terminating.
func requireGone(t *testing.T, name string) {
	t.Helper()
	var volume v1alpha1.LocalVolume
	err := envClient.Get(envtestCtx, client.ObjectKey{Name: name}, &volume)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("%s still exists with finalizers %v (err = %v); deleting a LocalVolume is the only "+
			"way out of phase Failed, so it must complete", name, volume.Finalizers, err)
	}
}

// requireFile asserts a tenant's file survived.
func requireFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("another volume's data is gone: %v", err)
	}
}

// Two records over one directory: the second is refused at provisioning, and
// deleting it, which is what its operator is told to do, must not take the first
// one's data with it.
func TestDeletingACollidingRecordKeepsTheOtherVolumesDirectory(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "rel-shared", 32000, 32099)
	dir := adoptedDir(t, filepath.Join(poolRoot, "ns-data"))
	data := filepath.Join(dir, "live.db")
	if err := os.WriteFile(data, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := createVolume(t, newAdoptedVolume("pvc-rel-live", nodeName, poolName, dir, 1<<30))
	stale := createVolume(t, newAdoptedVolume("pvc-rel-stale", nodeName, poolName, dir, 1<<30))
	kernel := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, kernel, poolFS)
	reconcileVolume(t, r, live.Name)
	reconcileVolume(t, r, stale.Name)

	owner := getVolume(t, live.Name)
	loser := getVolume(t, stale.Name)
	if owner.Status.Phase != v1alpha1.VolumePhaseReady || loser.Status.Phase != v1alpha1.VolumePhaseFailed {
		t.Fatalf("precondition: phases = %s, %s; want Ready, Failed", owner.Status.Phase, loser.Status.Phase)
	}
	requireWarningEvent(t, r, ReasonProjectIDCollision)

	deleteAndReconcile(t, r, stale.Name)

	requireFile(t, data)
	requireGone(t, stale.Name)
	if got := kernel.stamps[dir]; got != owner.Status.ProjectID {
		t.Errorf("project on %s = %d, want the owner's %d", dir, got, owner.Status.ProjectID)
	}
	if _, err := volumefs.ReadDescriptor(poolRoot, live.Name); err != nil {
		t.Errorf("the owner's descriptor: %v", err)
	}
	if _, err := volumefs.ReadDescriptor(poolRoot, stale.Name); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the released record's descriptor: err = %v, want not-exist", err)
	}
	// The object is gone, so the event is the only trace of what was left behind.
	event := requireWarningEvent(t, r, ReasonDirectoryKept)
	if !strings.Contains(event, dir) {
		t.Errorf("event does not name the directory: %s", event)
	}

	// The owner itself still releases normally.
	deleteAndReconcile(t, r, live.Name)
	requireGone(t, live.Name)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("stat %s = %v, want it removed with its owner", dir, err)
	}
}

// A directory that release leaves in place keeps its project ID, and with its record
// gone no LocalVolume says so. The next volume must not share that ID.
func TestAKeptDirectoryKeepsItsProjectIDFromBeingReused(t *testing.T) {
	requireEnvtest(t)

	const start = 21300
	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "rel-kept", start, start+99)
	dir := adoptedDir(t, filepath.Join(poolRoot, "pvc-rel-kept"))
	data := filepath.Join(dir, "data")
	if err := os.WriteFile(data, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := createVolume(t, newVolume("pvc-rel-kept", nodeName, poolName, dir, 1<<30))
	refused.Status.ProjectID = start + 1
	if err := envClient.Status().Update(envtestCtx, refused); err != nil {
		t.Fatal(err)
	}
	kernel := newFakeVolumeFilesystem()
	kernel.measureOnDisk = true
	kernel.stamps[dir] = start
	r := envVolumeReconciler(t, nodeName, kernel, poolFS)
	reconcileVolume(t, r, refused.Name)
	requireWarningEvent(t, r, ReasonProjectIDCollision)
	deleteAndReconcile(t, r, refused.Name)
	requireWarningEvent(t, r, ReasonDirectoryKept)
	requireGone(t, refused.Name)
	requireFile(t, data)

	next := createVolume(t, newVolume("pvc-rel-next", nodeName, poolName, filepath.Join(poolRoot, "pvc-rel-next"), 1<<30))
	reconcileVolume(t, r, next.Name)
	got := getVolume(t, next.Name)
	if got.Status.ProjectID != start+1 {
		t.Errorf("projectID = %d, want %d: %d is still on %s", got.Status.ProjectID, start+1, start, dir)
	}
	if got.Status.UsedBytes != 0 {
		t.Errorf("a new volume reports %d bytes used, which are the kept directory's", got.Status.UsedBytes)
	}
}

// A record deleted before it was ever provisioned holds no project ID, which must not
// read as "the directory's ID is no concern of mine".
func TestDeletingAnUnprovisionedRecordKeepsAStampedDirectory(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "rel-unprov", 32100, 32199)
	dir := adoptedDir(t, filepath.Join(poolRoot, "ns-data"))
	data := filepath.Join(dir, "live.db")
	if err := os.WriteFile(data, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	volume := newAdoptedVolume("pvc-rel-unprov", nodeName, poolName, dir, 1<<30)
	volume.Finalizers = []string{FinalizerNodeCleanup}
	createVolume(t, volume)
	kernel := newFakeVolumeFilesystem()
	kernel.stamps[dir] = 4242
	r := envVolumeReconciler(t, nodeName, kernel, poolFS)

	deleteAndReconcile(t, r, volume.Name)

	requireFile(t, data)
	requireGone(t, volume.Name)
}

// The directory is erased only once the kernel has said whose it is.
func TestReleaseBlocksWhileTheStampCannotBeRead(t *testing.T) {
	requireEnvtest(t)

	poolRoot, nodeName, poolName, poolFS := provisionFixture(t, "rel-unread", 32200, 32299)
	dir := filepath.Join(poolRoot, "pvc-rel-unread")
	volume := createVolume(t, newVolume("pvc-rel-unread", nodeName, poolName, dir, 1<<30))
	kernel := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, kernel, poolFS)
	reconcileVolume(t, r, volume.Name)

	kernel.verifyErr = errors.New("injected: FS_IOC_FSGETXATTR failed")
	result := deleteAndReconcile(t, r, volume.Name)
	if result.RequeueAfter <= 0 {
		t.Errorf("RequeueAfter = %v, want a retry", result.RequeueAfter)
	}
	requireFile(t, dir)
	if got := getVolume(t, volume.Name); !containsString(got.Finalizers, FinalizerNodeCleanup) {
		t.Fatalf("finalizers = %v, want %s held until the directory is dealt with", got.Finalizers, FinalizerNodeCleanup)
	}

	kernel.verifyErr = nil
	reconcileVolume(t, r, volume.Name)
	requireGone(t, volume.Name)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("stat %s = %v, want it removed on the retry", dir, err)
	}
}

// A cleanup record never holds a project ID, and the directory it erases was never
// adopted, so only another LocalVolume's claim on that ID can stop it. An ID nobody
// here holds is ordinary: a local-path-provisioner setup script that applies XFS
// quotas leaves one.
func TestALegacyCleanupRecordAndAStampedDirectory(t *testing.T) {
	requireEnvtest(t)

	for i, tc := range []struct {
		name string
		// holder is the node identity of a LocalVolume holding the directory's
		// project ID; empty for none.
		holder func(nodeName string) string
		kept   bool
	}{
		{name: "nobody", holder: func(string) string { return "" }},
		{name: "this-node", holder: func(n string) string { return n }, kept: true},
		// Project IDs are allocated per node, so every node hands out the same ones.
		{name: "other-node", holder: func(n string) string { return n + "-other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := uint32(32300 + 100*i)
			poolRoot, legacyPath, record, poolFS := legacyCleanupFixture(t, "rel-gc-"+tc.name, start, start+99)
			createVolume(t, record)
			kernel := newFakeVolumeFilesystem()
			kernel.stamps[legacyPath] = start + 50
			if holder := tc.holder(record.Spec.NodeID); holder != "" {
				other := createVolume(t, newVolume("pvc-rel-gc-holder-"+tc.name, holder,
					record.Spec.PoolName, filepath.Join(poolRoot, "holder"), 1<<30))
				other.Status.ProjectID = start + 50
				if err := envClient.Status().Update(envtestCtx, other); err != nil {
					t.Fatal(err)
				}
			}
			r := envVolumeReconciler(t, record.Spec.NodeID, kernel, poolFS)
			reconcileVolume(t, r, record.Name)
			deleteAndReconcile(t, r, record.Name)

			_, err := os.Stat(filepath.Join(legacyPath, "tenant-data.bin"))
			if tc.kept && err != nil {
				t.Fatalf("another volume's data is gone: %v", err)
			}
			if !tc.kept && !os.IsNotExist(err) {
				t.Fatalf("stat = %v; the legacy directory was not removed", err)
			}

			// Either way this node is finished with the record: legacy GC deletes the PV
			// and removes the finalizer on this signal alone.
			got := getVolume(t, record.Name)
			if got.Status.ReleasedAt == nil {
				t.Fatal("status.releasedAt is unset; legacy GC would wait for it forever")
			}
			condition := volumeReadyCondition(t, got)
			if condition == nil || condition.Reason != ReasonReleased {
				t.Fatalf("Ready condition = %+v, want reason %s", condition, ReasonReleased)
			}
			if kept := strings.Contains(condition.Message, "left in place"); kept != tc.kept {
				t.Errorf("condition message says left in place = %v, want %v: %s", kept, tc.kept, condition.Message)
			}
		})
	}
}
