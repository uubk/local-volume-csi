// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// TestNodeExpandVolumeAgainstARealGeneration is why this package has an
// envtest suite at all.
func TestNodeExpandVolumeAgainstARealGeneration(t *testing.T) {
	requireEnvtest(t)

	ctx := context.Background()
	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-expand-envtest")
	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := volumefs.CreateVolumeDir(target); err != nil {
		t.Fatal(err)
	}

	node := testNode("worker-expand", nil)
	pool := testPool("expand-pool", poolRoot)
	volume := testVolume("pvc-expand-envtest", "worker-expand", "expand-pool", volumePath)
	volume.Status = v1alpha1.LocalVolumeStatus{}

	for _, obj := range []client.Object{node, pool, volume} {
		if err := envClient.Create(ctx, obj); err != nil {
			t.Fatalf("creating %T: %v", obj, err)
		}
		t.Cleanup(func() { _ = envClient.Delete(ctx, obj) })
	}

	n := &Node{
		Client: envClient, APIReader: envClient,
		Mounter: newFakeMounter(), FS: newFakeVolumeFilesystem(),
		NodeName: "worker-expand", PollInterval: 10 * time.Millisecond,
		ExpandTimeout: 10 * time.Second,
	}

	// The agent's half: observe the current generation and report Ready.
	converge := func() {
		var current v1alpha1.LocalVolume
		if err := envClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &current); err != nil {
			t.Fatal(err)
		}
		current.Status.ObservedGeneration = current.Generation
		current.Status.Phase = v1alpha1.VolumePhaseReady
		current.Status.ProjectID = 70001
		current.Status.InodeLimit = 262144
		// Account mode: the kernel holds no block limit, so this stays
		// at zero no matter how large the request grows.
		current.Status.AppliedQuotaBytes = 0
		if err := envClient.Status().Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
	}

	var seeded v1alpha1.LocalVolume
	if err := envClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &seeded); err != nil {
		t.Fatal(err)
	}
	seeded.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	if err := envClient.Update(ctx, &seeded); err != nil {
		t.Fatal(err)
	}
	converge()

	// ControllerExpandVolume's half: patch spec.requestedBytes. The
	// apiserver bumps generation; nothing bumps observedGeneration yet.
	var expanded v1alpha1.LocalVolume
	if err := envClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &expanded); err != nil {
		t.Fatal(err)
	}
	before := expanded.Generation
	expanded.Spec.RequestedBytes = 20 << 30
	if err := envClient.Update(ctx, &expanded); err != nil {
		t.Fatal(err)
	}
	if expanded.Generation <= before {
		t.Fatalf("generation did not advance on a spec write (%d -> %d); the whole "+
			"wait condition rests on it doing so", before, expanded.Generation)
	}

	// The agent catches up while NodeExpandVolume is waiting.
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(100 * time.Millisecond)
		converge()
	}()

	resp, err := n.NodeExpandVolume(ctx, &csispec.NodeExpandVolumeRequest{
		VolumeId: volume.Name, VolumePath: target,
		CapacityRange: &csispec.CapacityRange{RequiredBytes: 20 << 30},
	})
	<-done
	if err != nil {
		t.Fatalf("NodeExpandVolume: %v", err)
	}
	if resp.GetCapacityBytes() != 20<<30 {
		t.Fatalf("capacity_bytes = %d, want %d", resp.GetCapacityBytes(), int64(20)<<30)
	}

	// And the field a wrong implementation would have waited on never
	// moved. This assertion is what makes the case above evidence rather
	// than a coincidence.
	var final v1alpha1.LocalVolume
	if err := envClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &final); err != nil {
		t.Fatal(err)
	}
	if final.Status.AppliedQuotaBytes != 0 {
		t.Fatalf("appliedQuotaBytes = %d, want 0 — this fixture is meant to be an "+
			"Account-mode volume, and if the field moves then this test no longer "+
			"discriminates the implementation this forbids", final.Status.AppliedQuotaBytes)
	}
}
