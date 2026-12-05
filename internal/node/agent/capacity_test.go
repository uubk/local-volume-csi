// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

func facts512GiB() *PoolFacts {
	return &PoolFacts{
		FilesystemID: 0x801,
		TotalBytes:   512 << 30,
		AvailBytes:   400 << 30,
		TotalInodes:  268435456,
		MaxInodes:    268435456,
		FreeInodes:   268000000,
	}
}

// facts1536GiB is 1.5 TiB at imaxpct=5 — the measured case, and
// the one the whole derive-by-zero change exists for. 161061248/2/1536 =
// 52428, well below the 262144 ceiling, so this fixture distinguishes the
// derived branch from the ceiling in a way facts512GiB() cannot: on
// facts512GiB() the derived value and the ceiling coincide exactly, so a
// derive implementation that was silently replaced with the ceiling
// constant would pass every test that only used it.
func facts1536GiB() *PoolFacts {
	return &PoolFacts{
		FilesystemID: 0x802,
		TotalBytes:   1536 << 30,
		AvailBytes:   1200 << 30,
		TotalInodes:  161061248,
		MaxInodes:    161061248,
		FreeInodes:   160000000,
	}
}

func TestPoolStatusForPopulatesCapacity(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.MaxInodeLimitPerGiB = 262144

	got := PoolStatusFor(pool, facts512GiB(), nil)

	if got.Name != "default" || got.Path != "/opt/default" {
		t.Errorf("name/path = %q/%q, want default//opt/default", got.Name, got.Path)
	}
	if got.FilesystemID != "0x801" {
		t.Errorf("filesystemID = %q, want %q (the documented format)", got.FilesystemID, "0x801")
	}
	if got.TotalBytes != 512<<30 {
		t.Errorf("totalBytes = %d, want %d", got.TotalBytes, int64(512<<30))
	}
	if got.InodesTotal != 268435456 {
		t.Errorf("inodesTotal = %d, want 268435456", got.InodesTotal)
	}
	// 268435456/2/512 = 262144.
	if got.EffectiveInodeLimitPerGiB != 262144 {
		t.Errorf("effectiveInodeLimitPerGiB = %d, want 262144", got.EffectiveInodeLimitPerGiB)
	}
}

// Zero capacityBytes derives the pool limit from the filesystem.
func TestPoolStatusForZeroCapacityDerivesFromFilesystem(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 0

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.PoolLimitBytes != 512<<30 {
		t.Errorf("poolLimitBytes = %d, want the filesystem total %d", got.PoolLimitBytes, int64(512<<30))
	}
}

func TestPoolStatusForExplicitCapacityCapsTheLimit(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 100 << 30

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.PoolLimitBytes != 100<<30 {
		t.Errorf("poolLimitBytes = %d, want the configured %d", got.PoolLimitBytes, int64(100<<30))
	}
}

// allocatable = min(fsAvail, poolLimit - reserved - allocated).
func TestPoolStatusForAllocatableTakesTheMinimum(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 512 << 30
	pool.Spec.ReservedBytes = 50 << 30

	// fsAvail is 400 GiB; poolLimit-reserved is 462 GiB. fsAvail wins.
	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.AllocatableBytes != 400<<30 {
		t.Errorf("allocatableBytes = %d, want fsAvail %d", got.AllocatableBytes, int64(400<<30))
	}
}

// Reserving more than the pool holds must clamp at zero, not go negative.
func TestPoolStatusForOverReservationClampsToZero(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 10 << 30
	pool.Spec.ReservedBytes = 100 << 30

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.AllocatableBytes != 0 {
		t.Errorf("allocatableBytes = %d, want 0", got.AllocatableBytes)
	}
}

// An explicit ratio is used as-is rather than derived.
func TestPoolStatusForExplicitInodeRatioWins(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.InodeLimitPerGiB = 1000
	pool.Spec.MaxInodeLimitPerGiB = 262144

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.EffectiveInodeLimitPerGiB != 1000 {
		t.Errorf("effectiveInodeLimitPerGiB = %d, want the explicit 1000", got.EffectiveInodeLimitPerGiB)
	}
}

// The derived branch on a large filesystem must actually derive, not just
// happen to land on the ceiling. facts512GiB()'s derived value (262144) is
// exactly the ceiling, so it cannot tell a real derivation apart from the
// derived branch being stubbed out to `return inodeRatioCeiling`.
func TestPoolStatusForDerivedRatioOnLargeFilesystem(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.MaxInodeLimitPerGiB = 262144
	pool.Spec.InodeLimitPerGiB = 0

	got := PoolStatusFor(pool, facts1536GiB(), nil)
	if got.EffectiveInodeLimitPerGiB != 52428 {
		t.Errorf("effectiveInodeLimitPerGiB = %d, want the derived 52428, not the ceiling", got.EffectiveInodeLimitPerGiB)
	}
}

// A pool's maxInodeLimitPerGiB set above the 262144 ceiling must not let the
// derived ratio exceed the ceiling — the three-way minimum
// still applies even when the pool's own clamp is looser than it.
func TestPoolStatusForDerivedRatioClampedAboveTheCeiling(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.MaxInodeLimitPerGiB = 500000
	pool.Spec.InodeLimitPerGiB = 0

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.EffectiveInodeLimitPerGiB != 262144 {
		t.Errorf("effectiveInodeLimitPerGiB = %d, want the ceiling 262144 even though maxInodeLimitPerGiB is looser", got.EffectiveInodeLimitPerGiB)
	}
}

// An explicit ratio above maxInodeLimitPerGiB must still be clamped down —
// the explicit path's own clamp, distinct from the derived path's ceiling
// clamp above.
func TestPoolStatusForExplicitRatioClampedByMaxInodeLimit(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.InodeLimitPerGiB = 500000
	pool.Spec.MaxInodeLimitPerGiB = 262144

	got := PoolStatusFor(pool, facts512GiB(), nil)
	if got.EffectiveInodeLimitPerGiB != 262144 {
		t.Errorf("effectiveInodeLimitPerGiB = %d, want clamped to maxInodeLimitPerGiB 262144", got.EffectiveInodeLimitPerGiB)
	}
}

// An unusable pool still appears, with capacity zeroed: poolCount should
// reflect configuration, and zero is the honest capacity for a pool that
// can back nothing.
func TestPoolStatusForUnusablePoolIsZeroedNotAbsent(t *testing.T) {
	pool := testPool("broken", nil, "")

	got := PoolStatusFor(pool, nil, nil)

	if got.Name != "broken" || got.Path != "/opt/broken" {
		t.Errorf("name/path = %q/%q, want broken//opt/broken", got.Name, got.Path)
	}
	if got.TotalBytes != 0 || got.AllocatableBytes != 0 || got.InodesTotal != 0 {
		t.Errorf("capacity = %+v, want all zero for an unusable pool", got)
	}
}

// Two pools on one filesystem must not advertise the same free space
// twice. This is the arithmetic that lies to the scheduler if
// it is wrong.
func TestRollupDeduplicatesSharedFilesystem(t *testing.T) {
	shared := &PoolFacts{
		FilesystemID: 0x801,
		TotalBytes:   512 << 30,
		AvailBytes:   400 << 30,
		TotalInodes:  268435456,
		MaxInodes:    268435456,
		FreeInodes:   268000000,
	}
	poolA := testPool("a", nil, "")
	poolB := testPool("b", nil, "")

	statuses := []v1alpha1.PoolStatus{
		PoolStatusFor(poolA, shared, nil),
		PoolStatusFor(poolB, shared, nil),
	}
	got := Rollup(statuses)

	if got.PoolCount != 2 {
		t.Errorf("poolCount = %d, want 2", got.PoolCount)
	}
	if got.CapacityBytes != 512<<30 {
		t.Errorf("capacityBytes = %d, want %d — the filesystem counted once, not twice",
			got.CapacityBytes, int64(512<<30))
	}
	if got.InodesTotal != 268435456 {
		t.Errorf("inodesTotal = %d, want 268435456 counted once", got.InodesTotal)
	}
	if got.AllocatableBytes != 400<<30 {
		t.Errorf("allocatableBytes = %d, want the filesystem's %d, not double it",
			got.AllocatableBytes, int64(400<<30))
	}
}

// Distinct filesystems genuinely add up.
func TestRollupSumsDistinctFilesystems(t *testing.T) {
	first := &PoolFacts{FilesystemID: 0x801, TotalBytes: 100 << 30, AvailBytes: 80 << 30, TotalInodes: 1000, MaxInodes: 1000}
	second := &PoolFacts{FilesystemID: 0x802, TotalBytes: 200 << 30, AvailBytes: 150 << 30, TotalInodes: 2000, MaxInodes: 2000}

	statuses := []v1alpha1.PoolStatus{
		PoolStatusFor(testPool("a", nil, ""), first, nil),
		PoolStatusFor(testPool("b", nil, ""), second, nil),
	}
	got := Rollup(statuses)

	if got.CapacityBytes != 300<<30 {
		t.Errorf("capacityBytes = %d, want %d", got.CapacityBytes, int64(300<<30))
	}
	if got.InodesTotal != 3000 {
		t.Errorf("inodesTotal = %d, want 3000", got.InodesTotal)
	}
	if got.AllocatableBytes != 230<<30 {
		t.Errorf("allocatableBytes = %d, want %d", got.AllocatableBytes, int64(230<<30))
	}
}

// Unusable pools contribute nothing but still count.
func TestRollupCountsUnusablePoolsWithoutCapacity(t *testing.T) {
	good := facts512GiB()
	statuses := []v1alpha1.PoolStatus{
		PoolStatusFor(testPool("good", nil, ""), good, nil),
		PoolStatusFor(testPool("broken", nil, ""), nil, nil),
	}
	got := Rollup(statuses)

	if got.PoolCount != 2 {
		t.Errorf("poolCount = %d, want 2", got.PoolCount)
	}
	if got.CapacityBytes != 512<<30 {
		t.Errorf("capacityBytes = %d, want only the usable pool's %d",
			got.CapacityBytes, int64(512<<30))
	}
}

// The per-volume ratio resolves spec.inodeLimitPerGiB against the pool.
// Every row names the wrong implementation it exists to catch.
func TestVolumeInodeRatio(t *testing.T) {
	// A 512 GiB filesystem at the mkfs default imaxpct=25 delivers
	// 524,288 inodes per GiB, so the derivation lands exactly on 262144
	// — this is the tier the old constant was written against.
	facts := &PoolFacts{
		TotalBytes:  512 << 30,
		TotalInodes: 268435456,
		MaxInodes:   268435456,
	}

	cases := []struct {
		name    string
		pool    v1alpha1.LocalVolumePoolSpec
		volume  int64
		want    int64
		catches string
	}{
		{
			name:    "zero falls back to the pool derivation",
			pool:    v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262144},
			volume:  0,
			want:    262144,
			catches: "an implementation that treats 0 as an explicit ratio of 0, which is unlimited to the kernel",
		},
		{
			name:    "an explicit volume ratio overrides the pool derivation",
			pool:    v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262144},
			volume:  65536,
			want:    65536,
			catches: "an implementation that ignores spec.inodeLimitPerGiB entirely; note 65536 != the derived 262144, so the difference is observable",
		},
		{
			name:    "an explicit volume ratio overrides an explicit pool ratio",
			pool:    v1alpha1.LocalVolumePoolSpec{InodeLimitPerGiB: 16384, MaxInodeLimitPerGiB: 262144},
			volume:  65536,
			want:    65536,
			catches: "an implementation where the pool's explicit ratio wins over the StorageClass override; all three numbers differ, so no two of them coincide",
		},
		{
			name:    "the volume ratio is clamped by maxInodeLimitPerGiB",
			pool:    v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 32768},
			volume:  1000000,
			want:    32768,
			catches: "an unclamped override, which is the cross-tenant oversubscription the clamp closes",
		},
		{
			name:    "an explicit volume ratio above 262144 is NOT clamped to the ceiling",
			pool:    v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 1048576},
			volume:  524288,
			want:    524288,
			catches: "an implementation that applies the 262144 ceiling to an explicit ratio; the ceiling bounds the DERIVATION, not an admin who has decided otherwise",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := v1alpha1.LocalVolumePool{Spec: tc.pool}
			volume := &v1alpha1.LocalVolume{
				Spec: v1alpha1.LocalVolumeSpec{InodeLimitPerGiB: tc.volume},
			}
			if got := volumeInodeRatio(pool, volume, facts); got != tc.want {
				t.Fatalf("volumeInodeRatio = %d, want %d\ncatches: %s", got, tc.want, tc.catches)
			}
		})
	}
}

// PoolStatusFor publishes a POOL's ratio, which cannot depend
// on any one volume. This pins that the new per-volume wrapper was not
// wired into it by a search-and-replace.
func TestPoolStatusIgnoresPerVolumeInodeRatios(t *testing.T) {
	facts := &PoolFacts{TotalBytes: 512 << 30, TotalInodes: 268435456, MaxInodes: 268435456}
	pool := v1alpha1.LocalVolumePool{
		Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262144},
	}

	got := PoolStatusFor(pool, facts, nil)
	if got.EffectiveInodeLimitPerGiB != 262144 {
		t.Fatalf("effectiveInodeLimitPerGiB = %d, want the pool derivation 262144",
			got.EffectiveInodeLimitPerGiB)
	}
}

// aggVolume builds a LocalVolume for aggregation tests. Only the fields
// aggregation reads are set, so a test cannot accidentally depend on a
// field the aggregator has no business touching.
func aggVolume(name, poolName string, mutate ...func(*v1alpha1.LocalVolume)) v1alpha1.LocalVolume {
	volume := v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            "worker-07",
			PoolName:          poolName,
			RequestedBytes:    10 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:             v1alpha1.VolumePhaseReady,
			UsedBytes:         4 << 30,
			InodeLimit:        2_621_440,
			AppliedInodeLimit: 2_621_440,
			AppliedQuotaBytes: 10 << 30,
		},
	}
	for _, m := range mutate {
		m(&volume)
	}
	return volume
}

func TestPoolStatusForAggregatesVolumes(t *testing.T) {
	volumes := []v1alpha1.LocalVolume{
		aggVolume("a", "default"),
		aggVolume("b", "default"),
		// A volume in a different pool on the same node must not count
		// against this pool's budget.
		aggVolume("c", "archive"),
	}

	got := PoolStatusFor(testPool("default", nil, ""), facts512GiB(), volumes)

	if got.AllocatedBytes != 20<<30 {
		t.Errorf("allocatedBytes = %d, want %d (2 x 10Gi at overcommit 100); "+
			"counting the archive volume too gives 30Gi",
			got.AllocatedBytes, int64(20<<30))
	}
	if got.UsedBytes != 8<<30 {
		t.Errorf("usedBytes = %d, want %d (2 x 4Gi)", got.UsedBytes, int64(8<<30))
	}
	if got.InodesAllocated != 5_242_880 {
		t.Errorf("inodesAllocated = %d, want 5242880 (2 x 2621440)", got.InodesAllocated)
	}
	if got.VolumeCount != 2 {
		t.Errorf("volumeCount = %d, want 2", got.VolumeCount)
	}
}

// Overcommit divides the booking, never the enforcement: a 400% volume
// books a quarter of its request. Σ requestedBytes here is
// 10Gi, which is the bug the reservation formula exists to prevent.
func TestPoolStatusForBooksTheReservationNotTheRequest(t *testing.T) {
	over := aggVolume("over", "default", func(v *v1alpha1.LocalVolume) {
		v.Spec.OvercommitPercent = 400
	})

	got := PoolStatusFor(testPool("default", nil, ""), facts512GiB(),
		[]v1alpha1.LocalVolume{over})

	if got.AllocatedBytes != 2560<<20 {
		t.Fatalf("allocatedBytes = %d, want %d (10Gi at overcommit 400).\n"+
			"  %d means the sum ran over spec.requestedBytes rather than the "+
			"reservation -- conflating the two is a bug.",
			got.AllocatedBytes, int64(2560<<20), int64(10<<30))
	}
}

// TestPoolStatusForAllocatableSubtractsWhatVolumesBook is the whole point
// of capacity reporting: without it allocatedBytes is always zero, so
// allocatableBytes reported filesystem headroom rather than the pool budget
// and the admission check was approximate.
func TestPoolStatusForAllocatableSubtractsWhatVolumesBook(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 100 << 30
	pool.Spec.ReservedBytes = 10 << 30

	// facts512GiB() has AvailBytes 400Gi, deliberately not the binding
	// constraint -- if it were, this test could not tell the pool budget
	// from filesystem headroom.
	got := PoolStatusFor(pool, facts512GiB(), []v1alpha1.LocalVolume{
		aggVolume("a", "default"),
		aggVolume("b", "default"),
	})

	// 100Gi limit - 10Gi reserved - 20Gi booked = 70Gi.
	if got.AllocatableBytes != 70<<30 {
		t.Fatalf("allocatableBytes = %d, want %d.\n"+
			"  %d means the volumes were not subtracted at all -- the "+
			"pre-subsystem-5 behaviour, where the number is filesystem headroom "+
			"rather than the pool budget.",
			got.AllocatableBytes, int64(70<<30), int64(90<<30))
	}
}

// TestPoolStatusForCountsEveryPhase: there is no phase
// filter on allocatedBytes or volumeCount. Each row names the
// implementation that would drop it.
func TestPoolStatusForCountsEveryPhase(t *testing.T) {
	cases := []struct {
		name       string
		phase      v1alpha1.VolumePhase
		deleted    bool
		inodeLimit int64
		wantInodes int64
		catches    string
	}{
		{
			name: "Pending", phase: v1alpha1.VolumePhasePending,
			inodeLimit: 0, wantInodes: 0,
			catches: "a `phase == Ready` filter. This is the row that matters most: " +
				"the controller has ALREADY admitted this volume against this pool " +
				" and created the CR, so leaving it out until the agent " +
				"provisions it lets a second CreateVolume admit against capacity the " +
				"first one has taken. inodeLimit is realistically 0 here: applyUsage " +
				"has not run yet, so there is no rating to sum, unlike allocatedBytes " +
				"which is already fully booked",
		},
		{
			name: "Stamping", phase: v1alpha1.VolumePhaseStamping,
			inodeLimit: 0, wantInodes: 0,
			catches: "an adoption walk in progress still holds the whole tree. " +
				"inodeLimit is realistically 0 here too, for the same reason as " +
				"Pending: applyUsage has not run yet",
		},
		{
			name: "Ready", phase: v1alpha1.VolumePhaseReady,
			inodeLimit: 2_621_440, wantInodes: 2_621_440,
			catches: "the baseline. If this row fails, aggregation is broken outright " +
				"rather than over-filtered",
		},
		{
			name: "Failed", phase: v1alpha1.VolumePhaseFailed,
			inodeLimit: 2_621_440, wantInodes: 2_621_440,
			catches: "a `phase != Failed` filter. Counting it is the conservative " +
				"direction: the directory may exist",
		},
		{
			name: "Orphaned", phase: v1alpha1.VolumePhaseOrphaned,
			inodeLimit: 2_621_440, wantInodes: 2_621_440,
			catches: "a filter that drops volumes whose node vanished. If this " +
				"node's identity has come back, the data is still on its disk",
		},
		{
			name: "Releasing", phase: v1alpha1.VolumePhaseReleasing, deleted: true,
			inodeLimit: 2_621_440, wantInodes: 2_621_440,
			catches: "a `deletionTimestamp == nil` filter. A releasing volume still " +
				"occupies disk until its directory is gone; the object disappearing " +
				"is the release event, not the deletion timestamp appearing",
		},
		{
			name: "Retained", phase: v1alpha1.VolumePhaseRetained,
			inodeLimit: 2_621_440, wantInodes: 2_621_440,
			catches: "a filter that drops unbound volumes. A retained volume still " +
				"holds both its data and its quota",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			volume := aggVolume("v", "default", func(v *v1alpha1.LocalVolume) {
				v.Status.Phase = tc.phase
				v.Status.InodeLimit = tc.inodeLimit
				if tc.deleted {
					stamp := metav1.NewTime(time.Now())
					v.DeletionTimestamp = &stamp
					v.Finalizers = []string{"localvolume.k8s.maxf.dev/cleanup"}
				}
			})

			got := PoolStatusFor(testPool("default", nil, ""), facts512GiB(),
				[]v1alpha1.LocalVolume{volume})

			if got.AllocatedBytes != 10<<30 || got.VolumeCount != 1 {
				t.Fatalf("phase %s: allocatedBytes = %d, volumeCount = %d; "+
					"want 10Gi and 1\ncatches: %s",
					tc.phase, got.AllocatedBytes, got.VolumeCount, tc.catches)
			}
			if got.InodesAllocated != tc.wantInodes {
				t.Fatalf("phase %s: inodesAllocated = %d, want %d\ncatches: %s",
					tc.phase, got.InodesAllocated, tc.wantInodes, tc.catches)
			}
		})
	}
}

// TestPoolStatusForSumsTheRatingNotTheAppliedInodeLimit keeps the sum on the rating.
func TestPoolStatusForSumsTheRatingNotTheAppliedInodeLimit(t *testing.T) {
	// An Account-mode volume: the kernel holds no inode limit, so
	// appliedInodeLimit is 0 permanently, while inodeLimit
	// still records the rating the volume would be held to.
	account := aggVolume("adopted", "default", func(v *v1alpha1.LocalVolume) {
		v.Spec.QuotaMode = v1alpha1.QuotaModeAccount
		v.Status.AppliedInodeLimit = 0
		v.Status.AppliedQuotaBytes = 0
		v.Status.InodeLimit = 2_621_440
	})

	got := PoolStatusFor(testPool("default", nil, ""), facts512GiB(),
		[]v1alpha1.LocalVolume{account})

	if got.InodesAllocated != 2_621_440 {
		t.Fatalf("inodesAllocated = %d, want 2621440.\n"+
			"  0 means the sum ran over status.appliedInodeLimit, which is 0 in "+
			"Account mode -- so inodesAllocated reads 0 across an entire "+
			"Account-mode node, and that is the mode the whole preflight "+
			"workflow runs in. InodeCapacityOversubscribed would then report "+
			"nothing on exactly the nodes preflight is trying to clear for "+
			"Enforce.", got.InodesAllocated)
	}
}

// TestPoolStatusForUninspectedPoolStillReportsItsVolumes keeps an unusable pool listed.
func TestPoolStatusForUninspectedPoolStillReportsItsVolumes(t *testing.T) {
	got := PoolStatusFor(testPool("default", nil, ""), nil, []v1alpha1.LocalVolume{
		aggVolume("a", "default"),
		aggVolume("b", "default"),
	})

	if got.AllocatedBytes != 20<<30 || got.VolumeCount != 2 {
		t.Errorf("allocatedBytes = %d, volumeCount = %d; want 20Gi and 2.\n"+
			"  Zeroes mean the early return for facts == nil skipped the "+
			"aggregation. The zeroing is about CAPACITY: a "+
			"pool whose path failed to stat still knows how many volumes are "+
			"assigned to it, and an operator staring at a NotReady node needs "+
			"to see they are stranded there.",
			got.AllocatedBytes, got.VolumeCount)
	}
	if got.TotalBytes != 0 || got.AllocatableBytes != 0 || got.InodesTotal != 0 {
		t.Errorf("totalBytes = %d, allocatableBytes = %d, inodesTotal = %d; all "+
			"three must stay zero for an uninspected pool",
			got.TotalBytes, got.AllocatableBytes, got.InodesTotal)
	}
}

// TestPoolStatusForOverbookedPoolClampsAllocatableToZero guards the
// subtraction going negative now that AllocatedBytes can be large.
func TestPoolStatusForOverbookedPoolClampsAllocatableToZero(t *testing.T) {
	pool := testPool("default", nil, "")
	pool.Spec.CapacityBytes = 15 << 30

	got := PoolStatusFor(pool, facts512GiB(), []v1alpha1.LocalVolume{
		aggVolume("a", "default"),
		aggVolume("b", "default"),
	})
	if got.AllocatableBytes != 0 {
		t.Fatalf("allocatableBytes = %d, want 0; 15Gi of limit against 20Gi booked "+
			"must clamp rather than report a negative headroom that min64 would "+
			"then pick as the smaller number", got.AllocatableBytes)
	}
}

// statfs reports fewer inodes the less space is free. A limit that followed would
// tighten on every volume as the pool fills, and lock out one that has more files.
func TestTheDefaultInodeRatioDoesNotDependOnHowFullThePoolIs(t *testing.T) {
	pool := v1alpha1.LocalVolumePool{}
	empty := PoolFacts{FilesystemID: 1, TotalBytes: 100 << 30, AvailBytes: 100 << 30,
		TotalInodes: 40_000_000, FreeInodes: 40_000_000, MaxInodes: 40_000_000}
	full := empty
	full.AvailBytes, full.TotalInodes, full.FreeInodes = 1<<20, 2000, 500

	before, after := PoolStatusFor(pool, &empty, nil), PoolStatusFor(pool, &full, nil)
	if before.EffectiveInodeLimitPerGiB != 200_000 || after.EffectiveInodeLimitPerGiB != 200_000 {
		t.Errorf("ratio = %d empty and %d full, want 200000 for both",
			before.EffectiveInodeLimitPerGiB, after.EffectiveInodeLimitPerGiB)
	}
	if after.InodesMax != 40_000_000 || after.InodesTotal != 2000 {
		t.Errorf("inodesMax = %d, inodesTotal = %d, want 40000000 and 2000", after.InodesMax, after.InodesTotal)
	}
}

// The display strings feed kubectl's columns, so they must agree with the
// numeric totals they are derived from.
func TestRollupFillsDisplay(t *testing.T) {
	got := Rollup([]v1alpha1.PoolStatus{{
		Name: "a", FilesystemID: "0x801",
		TotalBytes: 400 << 30, FilesystemAvailBytes: 376 << 30, PoolLimitBytes: 400 << 30,
		AllocatedBytes: 343 << 30, UsedBytes: 16 << 30, AllocatableBytes: 57 << 30,
	}})
	want := v1alpha1.LocalVolumeNodeDisplay{
		Capacity: "400Gi", Allocated: "343Gi (85%)", Used: "16Gi (4%)", Available: "57Gi",
	}
	if got.Display == nil || *got.Display != want {
		t.Errorf("display = %+v, want %+v", got.Display, want)
	}
}

func TestApplyUsageFillsDisplay(t *testing.T) {
	volume := &v1alpha1.LocalVolume{Spec: v1alpha1.LocalVolumeSpec{RequestedBytes: 2 << 30}}
	applyUsage(volume, 524288, &VolumeUsage{BlockBytes: 77746176, InodeCount: 32})
	want := v1alpha1.LocalVolumeDisplay{Size: "2Gi", Used: "74.1Mi (3%)", Inodes: "32 (0%)"}
	if volume.Status.Display == nil || *volume.Status.Display != want {
		t.Errorf("display = %+v, want %+v", volume.Status.Display, want)
	}
}
