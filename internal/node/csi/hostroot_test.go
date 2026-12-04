// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"

	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// hostRootFixture builds a node whose pool and volume carry HOST paths
// (/pool and /pool/pvc-hostroot) backed by real directories under a
// temporary host root, and a service configured with that root. The API
// paths do not exist on this machine, so a call that skips the resolver
// cannot succeed by accident.
func hostRootFixture(t *testing.T) (*Node, *fakeMounter, string) {
	t.Helper()

	hostRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(hostRoot, "pool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := volumefs.CreateVolumeDir(filepath.Join(hostRoot, "pool", "pvc-hostroot")); err != nil {
		t.Fatalf("seeding the volume directory: %v", err)
	}

	m := newFakeMounter()
	n := newTestNode(t, "worker-01", m,
		testNode("worker-01", nil),
		testPool("default", "/pool"),
		testVolume("pvc-hostroot", "worker-01", "default", "/pool/pvc-hostroot"),
	)
	n.HostRoot = hostRoot
	return n, m, hostRoot
}

// TestNodePublishVolumeMountsTheSourceResolvedUnderTheHostRoot pins the
// bind mount's source: the CR's spec.path is a host path, and inside the
// container it is reachable only under the host root.
func TestNodePublishVolumeMountsTheSourceResolvedUnderTheHostRoot(t *testing.T) {
	n, m, hostRoot := hostRootFixture(t)
	target := filepath.Join(t.TempDir(), "target")

	if _, err := n.NodePublishVolume(context.Background(), &csispec.NodePublishVolumeRequest{
		VolumeId: "pvc-hostroot", TargetPath: target, VolumeCapability: mountCapability(rwo),
	}); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(hostRoot, "pool", "pvc-hostroot")
	if got := m.mounted[target]; got != want {
		t.Fatalf("mounted source = %q, want the API path resolved under the host root, %q", got, want)
	}
}

// TestNodeGetVolumeStatsReadsUsageFromThePoolResolvedUnderTheHostRoot is
// the quota half: ReadUsage opens the pool root to reach the filesystem,
// and that too is a host path.
func TestNodeGetVolumeStatsReadsUsageFromThePoolResolvedUnderTheHostRoot(t *testing.T) {
	n, _, hostRoot := hostRootFixture(t)
	target := filepath.Join(t.TempDir(), "target")
	if err := volumefs.CreateVolumeDir(target); err != nil {
		t.Fatal(err)
	}
	fs := n.FS.(*fakeVolumeFilesystem)
	fs.usage[70001] = agent.VolumeUsage{}

	if _, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-hostroot", VolumePath: target,
	}); err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(hostRoot, "pool"); fs.lastReadUsagePoolPath != want {
		t.Fatalf("ReadUsage's poolPath = %q, want the pool path resolved under the host root, %q",
			fs.lastReadUsagePoolPath, want)
	}
}
