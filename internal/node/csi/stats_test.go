// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"
	"path/filepath"
	"testing"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/agent"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// statsFixture builds a node hosting one Ready volume with a real
// directory, a real published target, and pre-programmed quota counters.
func statsFixture(t *testing.T, usage agent.VolumeUsage, mutate ...func(*v1alpha1.LocalVolume)) (
	*Node, string,
) {
	t.Helper()

	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-stats")
	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := volumefs.CreateVolumeDir(target); err != nil {
		t.Fatal(err)
	}

	volume := testVolume("pvc-stats", "worker-01", "default", volumePath, mutate...)
	n := newTestNode(t, "worker-01", newFakeMounter(),
		testNode("worker-01", nil), testPool("default", poolRoot), volume)
	n.FS.(*fakeVolumeFilesystem).usage[volume.Status.ProjectID] = usage
	return n, target
}

func usageByUnit(t *testing.T, resp *csispec.NodeGetVolumeStatsResponse) map[csispec.VolumeUsage_Unit]*csispec.VolumeUsage {
	t.Helper()
	byUnit := map[csispec.VolumeUsage_Unit]*csispec.VolumeUsage{}
	for _, u := range resp.GetUsage() {
		byUnit[u.GetUnit()] = u
	}
	if len(byUnit) != 2 {
		t.Fatalf("usage covers %d units, want BYTES and INODES", len(byUnit))
	}
	return byUnit
}

// TestNodeGetVolumeStatsReportsBothAxesAgainstTheRating is the
// central rule.
func TestNodeGetVolumeStatsReportsBothAxesAgainstTheRating(t *testing.T) {
	n, target := statsFixture(t,
		agent.VolumeUsage{
			BlockBytes: 4 << 30,
			InodeCount: 21044,
			BlockLimit: 0, // Account: nothing enforced.
			InodeLimit: 0,
		},
		func(v *v1alpha1.LocalVolume) {
			v.Spec.QuotaMode = v1alpha1.QuotaModeAccount
			v.Spec.RequestedBytes = 10 << 30
			v.Status.AppliedQuotaBytes = 0
			v.Status.AppliedInodeLimit = 0
			v.Status.InodeLimit = 2621440
		})

	resp, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-stats", VolumePath: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	byUnit := usageByUnit(t, resp)

	bytes := byUnit[csispec.VolumeUsage_BYTES]
	if bytes.GetTotal() != 10<<30 {
		t.Fatalf("BYTES total = %d, want spec.requestedBytes (%d); reporting "+
			"appliedQuotaBytes gives 0 in Account mode, the mode the entire "+
			"preflight runs in", bytes.GetTotal(), int64(10)<<30)
	}
	if bytes.GetUsed() != 4<<30 {
		t.Fatalf("BYTES used = %d, want %d", bytes.GetUsed(), int64(4)<<30)
	}
	if bytes.GetAvailable() != 6<<30 {
		t.Fatalf("BYTES available = %d, want %d", bytes.GetAvailable(), int64(6)<<30)
	}

	inodes := byUnit[csispec.VolumeUsage_INODES]
	if inodes.GetTotal() != 2621440 {
		t.Fatalf("INODES total = %d, want status.inodeLimit (2621440); "+
			"appliedInodeLimit is 0 in Account mode", inodes.GetTotal())
	}
	if inodes.GetUsed() != 21044 {
		t.Fatalf("INODES used = %d, want 21044", inodes.GetUsed())
	}
	if inodes.GetAvailable() != 2621440-21044 {
		t.Fatalf("INODES available = %d, want %d", inodes.GetAvailable(), 2621440-21044)
	}
}

// A volume over its rating is the ORDINARY state during the
// preflight, and CSI requires available to be non-negative. The wrong
// implementation is a bare total-used subtraction, which produces a
// negative number the spec forbids on precisely the volumes the
// preflight exists to find.
func TestNodeGetVolumeStatsClampsAvailableAtZero(t *testing.T) {
	n, target := statsFixture(t,
		agent.VolumeUsage{BlockBytes: 47 << 30, InodeCount: 9400000},
		func(v *v1alpha1.LocalVolume) {
			v.Spec.RequestedBytes = 1 << 30
			v.Status.InodeLimit = 5242880
		})

	resp, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-stats", VolumePath: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	for unit, u := range usageByUnit(t, resp) {
		if u.GetAvailable() < 0 {
			t.Fatalf("%v available = %d; CSI requires a non-negative value, and a "+
				"volume over its rating is the normal case during preflight",
				unit, u.GetAvailable())
		}
		if u.GetAvailable() != 0 {
			t.Fatalf("%v available = %d, want 0", unit, u.GetAvailable())
		}
	}
}

func TestNodeGetVolumeStatsRejectsMalformedRequests(t *testing.T) {
	n, target := statsFixture(t, agent.VolumeUsage{})

	for _, tc := range []struct {
		name string
		req  *csispec.NodeGetVolumeStatsRequest
	}{
		{name: "no volume id", req: &csispec.NodeGetVolumeStatsRequest{VolumePath: target}},
		{name: "no volume path", req: &csispec.NodeGetVolumeStatsRequest{VolumeId: "pvc-stats"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := n.NodeGetVolumeStats(context.Background(), tc.req)
			if got := status.Code(err); got != codes.InvalidArgument {
				t.Fatalf("error code = %v, want InvalidArgument", got)
			}
		})
	}
}

// Both NotFound cases csi-sanity asserts, and they are different
// questions: the volume does not exist at all, versus the volume exists
// but is not at that path.
func TestNodeGetVolumeStatsReportsNotFound(t *testing.T) {
	n, target := statsFixture(t, agent.VolumeUsage{})

	for _, tc := range []struct {
		name    string
		req     *csispec.NodeGetVolumeStatsRequest
		catches string
	}{
		{
			name:    "the volume does not exist",
			req:     &csispec.NodeGetVolumeStatsRequest{VolumeId: "pvc-nope", VolumePath: target},
			catches: "an implementation that maps every read failure to Internal",
		},
		{
			name:    "the volume is not published at that path",
			req:     &csispec.NodeGetVolumeStatsRequest{VolumeId: "pvc-stats", VolumePath: "some/path"},
			catches: "an implementation that ignores volume_path entirely and answers from the CR alone; csi-sanity asserts NotFound here, and this check is also what keeps a foreign volume out without an ownership lookup",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := n.NodeGetVolumeStats(context.Background(), tc.req)
			if got := status.Code(err); got != codes.NotFound {
				t.Fatalf("error code = %v, want NotFound\ncatches: %s", got, tc.catches)
			}
		})
	}
}

// A volume the agent has not provisioned yet has no project ID, and
// quotactl on project 0 answers for the filesystem's unstamped
// remainder — a large, plausible, entirely wrong number.
func TestNodeGetVolumeStatsRefusesAnUnprovisionedVolume(t *testing.T) {
	n, target := statsFixture(t, agent.VolumeUsage{},
		func(v *v1alpha1.LocalVolume) {
			v.Status.Phase = v1alpha1.VolumePhasePending
			v.Status.ProjectID = 0
		})

	_, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-stats", VolumePath: target,
	})
	if err == nil {
		t.Fatal("reported stats for a volume with no project ID; quotactl on project " +
			"0 answers for the filesystem's unstamped remainder")
	}
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
}

// The quota read is scoped by the POOL's path, not the volume's, because
// that is what identifies the filesystem the project ID lives in — the
// same rule ApplyLimits and the reconciler follow. A pool an admin
// deleted therefore has to fail rather than guess.
func TestNodeGetVolumeStatsRefusesWhenThePoolIsGone(t *testing.T) {
	n, target := statsFixture(t, agent.VolumeUsage{},
		func(v *v1alpha1.LocalVolume) { v.Spec.PoolName = "deleted" })

	_, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-stats", VolumePath: target,
	})
	if got := status.Code(err); got != codes.FailedPrecondition {
		t.Fatalf("error code = %v, want FailedPrecondition", got)
	}
}

// TestNodeGetVolumeStatsReadsUsageFromThePoolPath closes a gap the other
// tests above cannot see: fakeVolumeFilesystem keys usage purely on
// project ID (fixtures_test.go), so a NodeGetVolumeStats that passed
// volume.Spec.Path to ReadUsage instead of pool.Spec.Path would return
// byte-for-byte the same response every other test in this file checks —
// the FailedPrecondition guard in TestNodeGetVolumeStatsRefusesWhenThePoolIsGone
// only catches a caller that skips the pool read entirely, not one that
// reads it and then passes the wrong path onward. This test does not
// build on statsFixture, deliberately: it needs the pool's root kept
// separate from the volume's directory so the two paths cannot coincide
// by accident.
func TestNodeGetVolumeStatsReadsUsageFromThePoolPath(t *testing.T) {
	poolRoot := t.TempDir()
	volumePath := filepath.Join(poolRoot, "pvc-stats")
	if err := volumefs.CreateVolumeDir(volumePath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := volumefs.CreateVolumeDir(target); err != nil {
		t.Fatal(err)
	}

	volume := testVolume("pvc-stats", "worker-01", "default", volumePath)
	n := newTestNode(t, "worker-01", newFakeMounter(),
		testNode("worker-01", nil), testPool("default", poolRoot), volume)
	fs := n.FS.(*fakeVolumeFilesystem)
	fs.usage[volume.Status.ProjectID] = agent.VolumeUsage{}

	if _, err := n.NodeGetVolumeStats(context.Background(), &csispec.NodeGetVolumeStatsRequest{
		VolumeId: "pvc-stats", VolumePath: target,
	}); err != nil {
		t.Fatal(err)
	}

	if fs.lastReadUsagePoolPath != poolRoot {
		t.Fatalf("ReadUsage's poolPath = %q, want the POOL's path %q, not the volume's %q "+
			"", fs.lastReadUsagePoolPath, poolRoot, volumePath)
	}
}
