// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// TestVolumeReconcilerResolvesEveryPathUnderTheHostRoot guards the
// --host-root seam. The pool and the volume carry HOST paths (/pool and
// /pool/pvc-...) that do not exist on this machine, and the reconciler's
// HostRoot is a temporary directory. Every filesystem call has to land under
// that directory, and every call the fakes see has to arrive already
// resolved. A call site that hands an API path straight to the kernel fails
// here in one of three ways: a real directory operation hits / and fails,
// the pool fake refuses a path it was never configured for, or the recorded
// stamp names the wrong directory. The descriptor and the /etc/projects
// projection, on the other hand, must keep the HOST path: both are read on
// the host.
func TestVolumeReconcilerResolvesEveryPathUnderTheHostRoot(t *testing.T) {
	requireEnvtest(t)

	const (
		hostPoolPath   = "/pool"
		hostVolumePath = "/pool/pvc-env-hostroot"
		nodeName       = "env-hostroot"
		poolName       = "env-hostroot-pool"
	)
	hostRoot := t.TempDir()
	resolvedPool := filepath.Join(hostRoot, hostPoolPath)
	resolvedVolume := filepath.Join(hostRoot, hostVolumePath)
	if err := os.MkdirAll(resolvedPool, 0o700); err != nil {
		t.Fatal(err)
	}

	createNode(t, nodeName, map[string]string{
		"kubernetes.io/hostname": nodeName,
		"pool":                   poolName,
	})
	createPool(t, v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:               hostPoolPath,
			NodeSelector:       map[string]string{"pool": poolName},
			ProjectIDRange:     v1alpha1.ProjectIDRange{Start: 13100, End: 13199},
			MinInodesPerVolume: 8192,
		},
	})

	// Keyed by the RESOLVED path only, so an Inspect of the API path is
	// refused rather than answered.
	poolFS := &fakeFilesystem{results: map[string]fakeResult{
		resolvedPool: {facts: PoolFacts{
			FilesystemID: 0x801,
			TotalBytes:   512 << 30,
			AvailBytes:   400 << 30,
			TotalInodes:  268435456,
			MaxInodes:    268435456,
			FreeInodes:   268000000,
			BlockBytes:   fakeBlockBytes,
		}},
	}}
	fs := newFakeVolumeFilesystem()
	r := envVolumeReconciler(t, nodeName, fs, poolFS)
	r.HostRoot = hostRoot

	volume := createVolume(t, newVolume("pvc-env-hostroot", nodeName, poolName, hostVolumePath, 1<<30))
	reconcileVolume(t, r, volume.Name)

	got := getVolume(t, volume.Name)
	if got.Status.Phase != v1alpha1.VolumePhaseReady {
		t.Fatalf("phase = %q, want Ready (condition: %+v)", got.Status.Phase, volumeReadyCondition(t, got))
	}
	if info, err := os.Stat(resolvedVolume); err != nil || !info.IsDir() {
		t.Fatalf("the volume directory was not created under the host root at %s: %v", resolvedVolume, err)
	}
	if _, err := os.Stat(hostVolumePath); err == nil {
		t.Fatalf("%s exists on this machine: the API path reached the filesystem unresolved", hostVolumePath)
	}
	if id := fs.stamps[resolvedVolume]; id != got.Status.ProjectID {
		t.Fatalf("stamp on the resolved path %q = %d, want project %d; stamps = %v",
			resolvedVolume, id, got.Status.ProjectID, fs.stamps)
	}

	desc, err := volumefs.ReadDescriptor(resolvedPool, volume.Name)
	if err != nil {
		t.Fatalf("reading the descriptor under the resolved pool root: %v", err)
	}
	if desc.Path != hostVolumePath {
		t.Fatalf("descriptor path = %q, want the HOST path %q; descriptors are read on the host",
			desc.Path, hostVolumePath)
	}
	projects, err := os.ReadFile(r.Projection.ProjectsPath)
	if err != nil {
		t.Fatalf("reading the projection: %v", err)
	}
	if !strings.Contains(string(projects), ":"+hostVolumePath+"\n") || strings.Contains(string(projects), resolvedVolume) {
		t.Fatalf("/etc/projects projection = %q, want the HOST path %q and not the resolved one; xfs_quota reads it on the host",
			projects, hostVolumePath)
	}

	deleteAndReconcile(t, r, volume.Name)

	if _, err := os.Stat(resolvedVolume); !os.IsNotExist(err) {
		t.Fatalf("the volume directory survived the release under the host root: stat err = %v", err)
	}
	if _, err := volumefs.ReadDescriptor(resolvedPool, volume.Name); err == nil {
		t.Fatal("the descriptor survived the release under the host root")
	}
}
