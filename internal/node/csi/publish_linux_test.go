// SPDX-License-Identifier: Apache-2.0

//go:build linux

package csi

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/uubk/local-volume-csi/internal/linux/mount"
	"github.com/uubk/local-volume-csi/internal/linux/quota/testutil"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// A volume is published from a real XFS, the filesystem shuts down under the
// pod, and the target still has to come off.
func TestRealXFSUnpublishAfterTheFilesystemShutDown(t *testing.T) {
	testutil.RequireRoot(t)

	for _, tc := range []struct {
		name    string
		stacked int
	}{
		{name: "one mount", stacked: 1},
		{name: "stacked mounts", stacked: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testutil.NewFS(t, testutil.Options{})
			volumePath := filepath.Join(pool, "pvc-publish")
			if err := volumefs.CreateVolumeDir(volumePath); err != nil {
				t.Fatalf("creating the volume directory: %v", err)
			}
			mounter, err := mount.NewMounter()
			if err != nil {
				t.Fatalf("NewMounter: %v", err)
			}
			n := newTestNode(t, "worker-01", mounter,
				testNode("worker-01", nil), testPool("default", pool),
				testVolume("pvc-publish", "worker-01", "default", volumePath))

			target := filepath.Join(t.TempDir(), "target")
			t.Cleanup(func() {
				// Only for a failed run: a mount left on the target would
				// keep the filesystem busy.
				for i := 0; i < tc.stacked; i++ {
					_ = mounter.Unmount(target)
				}
			})
			if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
			}); err != nil {
				t.Fatalf("publish: %v", err)
			}
			for i := 1; i < tc.stacked; i++ {
				if err := mounter.Mount(volumePath, target, false); err != nil {
					t.Fatalf("stacking a second mount: %v", err)
				}
			}
			if err := os.WriteFile(filepath.Join(target, "data"), []byte("payload"), 0o600); err != nil {
				t.Fatalf("writing through the target: %v", err)
			}

			testutil.Shutdown(t, pool)
			if _, err := mounter.IsMountPoint(target); !mount.IsCorrupted(err) {
				t.Fatalf("IsMountPoint on the target = %v, want an error that marks a dead mount", err)
			}

			// Publishing again must refuse rather than stack a mount on a
			// target it cannot read.
			if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
				VolumeId: "pvc-publish", TargetPath: target, VolumeCapability: mountCapability(rwo),
			}); err == nil {
				t.Error("publish succeeded on a filesystem that has shut down")
			}

			// Twice, as kubelet may: the second call finds nothing left.
			for i := 1; i <= 2; i++ {
				if _, err := n.NodeUnpublishVolume(context.Background(), &csispec.NodeUnpublishVolumeRequest{
					VolumeId: "pvc-publish", TargetPath: target,
				}); err != nil {
					t.Fatalf("unpublish %d: %v", i, err)
				}
			}
			if _, err := os.Lstat(target); !os.IsNotExist(err) {
				t.Errorf("the target path survived unpublish (lstat error: %v)", err)
			}
			// Only the target's mounts went: the pool itself is still
			// mounted, and still dead.
			if _, err := mounter.IsMountPoint(pool); !mount.IsCorrupted(err) {
				t.Errorf("IsMountPoint on the pool = %v, want it still mounted and dead", err)
			}
		})
	}
}
