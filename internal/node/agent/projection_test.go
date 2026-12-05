// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

func projectionFixture(t *testing.T) (*ProjectionSyncer, string, string) {
	t.Helper()
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects")
	projid := filepath.Join(dir, "projid")
	return &ProjectionSyncer{ProjectsPath: projects, ProjidPath: projid}, projects, projid
}

func projectionVolume(name, nodeID, path string, projectID uint32, deleting bool) v1alpha1.LocalVolume {
	volume := v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.LocalVolumeSpec{NodeID: nodeID, Path: path},
		Status:     v1alpha1.LocalVolumeStatus{ProjectID: projectID},
	}
	if deleting {
		now := metav1.Now()
		volume.DeletionTimestamp = &now
		volume.Finalizers = []string{FinalizerNodeCleanup}
	}
	return volume
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(raw)
}

// SyncProjectFiles replaces every line whose ID is in a managed range, so
// the caller must pass the WHOLE set. The fixture holds five volumes and
// only two belong in the file.
func TestProjectionSyncerWritesEveryOwnedVolumeAndNothingElse(t *testing.T) {
	syncer, projects, projid := projectionFixture(t)

	pools := []v1alpha1.LocalVolumePool{{
		Spec: v1alpha1.LocalVolumePoolSpec{
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 1000, End: 1999},
		},
	}}
	volumes := []v1alpha1.LocalVolume{
		projectionVolume("pvc-keep-a", "worker-07", "/pool/pvc-keep-a", 1000, false),
		projectionVolume("pvc-keep-b", "worker-07", "/pool/pvc-keep-b", 1001, false),
		projectionVolume("pvc-other-node", "worker-02", "/pool/pvc-other-node", 1002, false),
		projectionVolume("pvc-deleting", "worker-07", "/pool/pvc-deleting", 1003, true),
		projectionVolume("pvc-unallocated", "worker-07", "/pool/pvc-unallocated", 0, false),
	}

	if err := syncer.Sync(pools, volumes, "worker-07"); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	got := readFileString(t, projects)
	for _, want := range []string{"1000:/pool/pvc-keep-a", "1001:/pool/pvc-keep-b"} {
		if !strings.Contains(got, want) {
			t.Fatalf("/etc/projects = %q, want it to contain %q", got, want)
		}
	}
	for _, unwanted := range []string{"pvc-other-node", "pvc-deleting", "pvc-unallocated"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("/etc/projects = %q, must not contain %q", got, unwanted)
		}
	}

	gotID := readFileString(t, projid)
	if !strings.Contains(gotID, "pvc-keep-a:1000") {
		t.Fatalf("/etc/projid = %q, want it to contain %q", gotID, "pvc-keep-a:1000")
	}
}

// The managed ranges have to reach SyncProjectFiles, or it cannot tell a
// stale line of ours from an admin's. Passing nil preserves everything,
// including the stale line this sync exists to remove.
func TestProjectionSyncerPassesTheManagedRanges(t *testing.T) {
	syncer, projects, _ := projectionFixture(t)

	seed := "" +
		"1500:/pool/pvc-deleted-last-week\n" + // ours, stale — must go
		"90001:/var/lib/kubelet/pods/abc\n" // kubelet's fsquota — must stay
	if err := os.WriteFile(projects, []byte(seed), 0o644); err != nil {
		t.Fatalf("seeding: %v", err)
	}

	pools := []v1alpha1.LocalVolumePool{{
		Spec: v1alpha1.LocalVolumePoolSpec{
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 1000, End: 1999},
		},
	}}
	volumes := []v1alpha1.LocalVolume{
		projectionVolume("pvc-current", "worker-07", "/pool/pvc-current", 1000, false),
	}

	if err := syncer.Sync(pools, volumes, "worker-07"); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	got := readFileString(t, projects)
	if strings.Contains(got, "pvc-deleted-last-week") {
		t.Fatalf("/etc/projects = %q, still holds a stale in-range line; the managed "+
			"ranges did not reach SyncProjectFiles", got)
	}
	if !strings.Contains(got, "90001:/var/lib/kubelet/pods/abc") {
		t.Fatalf("/etc/projects = %q, dropped kubelet's out-of-range line; these files "+
			"are node-global and we are not their only writer", got)
	}
	if !strings.Contains(got, "1000:/pool/pvc-current") {
		t.Fatalf("/etc/projects = %q, want it to contain our current allocation", got)
	}
}

// On Talos /etc is read-only. The first failure must be reported as
// ErrProjectionReadOnly so the caller logs it once, and later syncs must not
// write again.
func TestProjectionSyncerStopsAfterReadOnlyFilesystem(t *testing.T) {
	syncer, projects, projid := projectionFixture(t)
	writes := 0
	syncer.write = func(string, string, []volumefs.ProjectIDRange, []volumefs.ProjectEntry) error {
		writes++
		return &os.PathError{Op: "open", Path: projects + ".tmp1", Err: syscall.EROFS}
	}
	volumes := []v1alpha1.LocalVolume{projectionVolume("pvc-a", "worker-07", "/pool/pvc-a", 1000, false)}

	err := syncer.Sync(nil, volumes, "worker-07")
	if !errors.Is(err, ErrProjectionReadOnly) || !errors.Is(err, syscall.EROFS) {
		t.Fatalf("first Sync = %v, want ErrProjectionReadOnly wrapping EROFS", err)
	}
	for range 3 {
		if err := syncer.Sync(nil, volumes, "worker-07"); err != nil {
			t.Fatalf("Sync after EROFS = %v, want nil", err)
		}
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want 1: the syncer must stop once it knows the directory is read-only", writes)
	}
	for _, path := range []string{projects, projid} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s exists after a read-only failure", path)
		}
	}
}

// Any other failure may be transient and must not switch the projection off.
func TestProjectionSyncerKeepsTryingAfterOtherErrors(t *testing.T) {
	syncer, _, _ := projectionFixture(t)
	writes := 0
	syncer.write = func(string, string, []volumefs.ProjectIDRange, []volumefs.ProjectEntry) error {
		writes++
		return syscall.ENOSPC
	}
	for range 2 {
		err := syncer.Sync(nil, nil, "worker-07")
		if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrProjectionReadOnly) {
			t.Fatalf("Sync = %v, want ENOSPC and not ErrProjectionReadOnly", err)
		}
	}
	if writes != 2 {
		t.Fatalf("writes = %d, want 2", writes)
	}
}
