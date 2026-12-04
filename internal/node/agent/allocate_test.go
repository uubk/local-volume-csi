// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// noFiles is a filesystem on which no project holds anything.
func noFiles(uint32) (bool, error) { return false, nil }

func volumeWithID(name, nodeID string, projectID uint32) v1alpha1.LocalVolume {
	return v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.LocalVolumeSpec{NodeID: nodeID},
		Status:     v1alpha1.LocalVolumeStatus{ProjectID: projectID},
	}
}

// The gap is in the middle. An implementation returning max+1 would give
// 1003 and an implementation scanning from the top would give 1009.
func TestAllocateProjectIDPicksTheLowestFree(t *testing.T) {
	used := map[uint32]bool{1000: true, 1002: true}

	got, _, err := allocateProjectID(used, v1alpha1.ProjectIDRange{Start: 1000, End: 1010}, noFiles)
	if err != nil {
		t.Fatalf("allocateProjectID: %v", err)
	}
	if got != 1001 {
		t.Fatalf("allocateProjectID = %d, want 1001", got)
	}
}

// End itself must be allocatable. A loop written `id < r.End` passes every
// other test in this file and silently wastes one ID per pool — and
// reports exhaustion one volume early.
func TestAllocateProjectIDCanReturnTheRangeEnd(t *testing.T) {
	used := map[uint32]bool{1000: true}

	got, _, err := allocateProjectID(used, v1alpha1.ProjectIDRange{Start: 1000, End: 1001}, noFiles)
	if err != nil {
		t.Fatalf("allocateProjectID: %v", err)
	}
	if got != 1001 {
		t.Fatalf("allocateProjectID = %d, want 1001 (End must be inclusive)", got)
	}
}

// A full range reports exhaustion rather than handing back End+1, which
// belongs to whatever allocator owns the next range.
func TestAllocateProjectIDReportsExhaustion(t *testing.T) {
	used := map[uint32]bool{1000: true, 1001: true}

	got, _, err := allocateProjectID(used, v1alpha1.ProjectIDRange{Start: 1000, End: 1001}, noFiles)
	if !errors.Is(err, errProjectIDRangeExhausted) {
		t.Fatalf("err = %v (id %d), want errProjectIDRangeExhausted", err, got)
	}
}

// Project 0 means "no project" to XFS, so it is never handed out even if
// a range somehow starts there.
func TestAllocateProjectIDNeverReturnsZero(t *testing.T) {
	got, _, err := allocateProjectID(map[uint32]bool{}, v1alpha1.ProjectIDRange{Start: 0, End: 4}, noFiles)
	if err != nil {
		t.Fatalf("allocateProjectID: %v", err)
	}
	if got == 0 {
		t.Fatal("allocateProjectID returned 0, which XFS reads as no project at all")
	}
}

// A uint32 loop counter wraps to 0 at this bound and spins forever. The
// CRD caps End at 2^31-1, so this is unreachable through the API — but
// the function's contract should not rest on a schema limitation two
// packages away.
func TestAllocateProjectIDTerminatesAtTheTopOfTheRange(t *testing.T) {
	used := make(map[uint32]bool)
	for id := uint32(math.MaxUint32 - 3); ; id++ {
		used[id] = true
		if id == math.MaxUint32 {
			break
		}
	}

	if _, _, err := allocateProjectID(used, v1alpha1.ProjectIDRange{
		Start: math.MaxUint32 - 3, End: math.MaxUint32,
	}, noFiles); !errors.Is(err, errProjectIDRangeExhausted) {
		t.Fatalf("err = %v, want errProjectIDRangeExhausted", err)
	}
}

// Node-wide, not pool-wide: two pools can share a filesystem, where
// project IDs are one namespace. The fixture has two
// volumes on this node in different pools and one on another node.
func TestUsedProjectIDsSpansPoolsAndStopsAtTheNode(t *testing.T) {
	mine := volumeWithID("pvc-a", "worker-07", 1000)
	mine.Spec.PoolName = "fast"
	alsoMine := volumeWithID("pvc-b", "worker-07", 1001)
	alsoMine.Spec.PoolName = "bulk"
	theirs := volumeWithID("pvc-c", "worker-02", 1002)

	got := usedProjectIDs([]v1alpha1.LocalVolume{mine, alsoMine, theirs}, "worker-07", "")

	if !got[1000] || !got[1001] {
		t.Fatalf("used = %v, want both 1000 (pool fast) and 1001 (pool bulk)", got)
	}
	if got[1002] {
		t.Fatalf("used = %v, must not include 1002 — that volume is on worker-02", got)
	}
}

// A volume already holding an ID must not block its own reallocation on a
// retry, and a volume with no ID yet contributes nothing.
func TestUsedProjectIDsSkipsTheExcludedVolumeAndUnallocatedOnes(t *testing.T) {
	self := volumeWithID("pvc-self", "worker-07", 1000)
	pending := volumeWithID("pvc-pending", "worker-07", 0)
	other := volumeWithID("pvc-other", "worker-07", 1001)

	got := usedProjectIDs([]v1alpha1.LocalVolume{self, pending, other}, "worker-07", "pvc-self")

	if got[1000] {
		t.Fatalf("used = %v, must not include the excluded volume's own 1000", got)
	}
	if got[0] {
		t.Fatalf("used = %v, must not include 0 from an unallocated volume", got)
	}
	if !got[1001] {
		t.Fatalf("used = %v, want 1001", got)
	}
}

// allocationFixture is a reconciler over a fake kernel and a pool on a real
// directory, holding the given volumes.
func allocationFixture(t *testing.T, idRange v1alpha1.ProjectIDRange, volumes ...*v1alpha1.LocalVolume) (
	*VolumeReconciler, *fakeVolumeFilesystem, *v1alpha1.LocalVolumePool,
) {
	t.Helper()
	builder := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithStatusSubresource(&v1alpha1.LocalVolume{})
	for _, volume := range volumes {
		builder = builder.WithObjects(volume)
	}
	api := builder.Build()
	fs := newFakeVolumeFilesystem()
	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: t.TempDir(), ProjectIDRange: idRange},
	}
	return &VolumeReconciler{Client: api, APIReader: api, FS: fs}, fs, pool
}

func allocationTarget(pool *v1alpha1.LocalVolumePool) *v1alpha1.LocalVolume {
	volume := volumeWithID("pvc-target", "worker-07", 0)
	volume.Spec.PoolName = pool.Name
	volume.Spec.Path = filepath.Join(pool.Spec.Path, volume.Name)
	return &volume
}

// A directory outlives its LocalVolume when the cluster is reinstalled over the
// data disk, when etcd is restored from before the volume, when an orphan is
// given up and its node returns, and when release leaves it in place. It keeps
// its project ID, so a new volume given the same one is charged for the old data.
func TestNextProjectIDSkipsIDsThatLeftoverDirectoriesCarry(t *testing.T) {
	described := volumeWithID("pvc-described", "worker-07", 1001)
	r, fs, pool := allocationFixture(t, v1alpha1.ProjectIDRange{Start: 1000, End: 1099}, &described)

	fs.limits[1000] = VolumeUsage{BlockBytes: 8 << 30, InodeCount: 12000}
	// An empty directory, which still counts as one inode.
	fs.limits[1002] = VolumeUsage{InodeCount: 1}
	// Limits without a file are what an interrupted release leaves behind,
	// and charge nobody for anything.
	fs.limits[1003] = VolumeUsage{BlockLimit: 1 << 30, InodeLimit: 8192}

	id, err := r.nextProjectID(context.Background(), allocationTarget(pool), pool)
	if err != nil {
		t.Fatalf("nextProjectID: %v", err)
	}
	if id != 1003 {
		t.Fatalf("allocated %d, want 1003: 1000 and 1002 are carried by directories no "+
			"LocalVolume describes and 1001 belongs to a volume", id)
	}
}

func TestNextProjectIDSaysWhoHoldsAnExhaustedRange(t *testing.T) {
	described := volumeWithID("pvc-described", "worker-07", 1001)
	// Holds an ID outside the range, which is not part of the range's count.
	outside := volumeWithID("pvc-outside", "worker-07", 5000)
	r, fs, pool := allocationFixture(t, v1alpha1.ProjectIDRange{Start: 1000, End: 1003}, &described, &outside)
	for _, id := range []uint32{1000, 1002, 1003} {
		fs.limits[id] = VolumeUsage{InodeCount: 1}
	}

	id, err := r.nextProjectID(context.Background(), allocationTarget(pool), pool)
	if !errors.Is(err, errProjectIDRangeExhausted) {
		t.Fatalf("id = %d, err = %v, want errProjectIDRangeExhausted", id, err)
	}
	for _, want := range []string{"1000-1003", "1 held by LocalVolumes", "3 held by files"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q does not mention %q; deleting volumes frees only the IDs "+
				"LocalVolumes hold", err, want)
		}
	}
}

// A LocalVolume restored without its status, or a leftover directory that is
// adopted, already owns the ID its directory carries. Any other ID would be
// refused against that stamp as a collision, which is terminal.
func TestNextProjectIDKeepsTheIDTheVolumesOwnDirectoryCarries(t *testing.T) {
	other := volumeWithID("pvc-other", "worker-07", 1005)
	for _, tc := range []struct {
		name    string
		carried uint32
		want    uint32
	}{
		{name: "free ID in range", carried: 1004, want: 1004},
		{name: "ID another volume holds", carried: 1005, want: 1000},
		{name: "ID outside the pool's range", carried: 4242, want: 1000},
		{name: "never stamped", carried: 0, want: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fs, pool := allocationFixture(t, v1alpha1.ProjectIDRange{Start: 1000, End: 1099}, other.DeepCopy())
			target := allocationTarget(pool)
			if err := os.Mkdir(target.Spec.Path, 0o777); err != nil {
				t.Fatal(err)
			}
			fs.stamps[target.Spec.Path] = tc.carried
			if tc.carried != 0 {
				fs.limits[tc.carried] = VolumeUsage{BlockBytes: 1 << 20, InodeCount: 7}
			}

			id, err := r.nextProjectID(context.Background(), target, pool)
			if err != nil {
				t.Fatalf("nextProjectID: %v", err)
			}
			if id != tc.want {
				t.Fatalf("allocated %d, want %d", id, tc.want)
			}
		})
	}
}

// One quota lookup per allocation in the ordinary case: the IDs volumes hold are
// already known to be taken, and the scan stops at the first free one.
func TestAllocateProjectIDAsksOnlyAboutIDsNoVolumeHolds(t *testing.T) {
	var asked []uint32
	id, skipped, err := allocateProjectID(
		map[uint32]bool{1000: true, 1001: true, 1003: true},
		v1alpha1.ProjectIDRange{Start: 1000, End: 1099},
		func(id uint32) (bool, error) {
			asked = append(asked, id)
			return id == 1002, nil
		})
	if err != nil || id != 1004 || skipped != 1 {
		t.Fatalf("allocateProjectID = %d, %d, %v, want 1004 with 1 skipped", id, skipped, err)
	}
	if want := []uint32{1002, 1004}; !slices.Equal(asked, want) {
		t.Fatalf("asked the kernel about %v, want only %v", asked, want)
	}
}

// An ID whose state cannot be read is not free, and neither is the next one.
func TestNextProjectIDAllocatesNothingWhenTheKernelCannotAnswer(t *testing.T) {
	r, fs, pool := allocationFixture(t, v1alpha1.ProjectIDRange{Start: 1000, End: 1099})
	fs.readUsageErr = errors.New("injected: input/output error")

	id, err := r.nextProjectID(context.Background(), allocationTarget(pool), pool)
	if !errors.Is(err, errProjectIDUnknown) || id != 0 {
		t.Fatalf("nextProjectID = %d, %v, want 0 and errProjectIDUnknown", id, err)
	}
}
