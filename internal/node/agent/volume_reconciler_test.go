// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

func usageVolume(requestedBytes int64, overcommit int32, mode v1alpha1.QuotaMode) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		Spec: v1alpha1.LocalVolumeSpec{
			RequestedBytes:    requestedBytes,
			OvercommitPercent: overcommit,
			QuotaMode:         mode,
		},
	}
}

// The reservation is the request divided by the overcommit factor; the
// applied block limit is the FULL request regardless, because overcommit
// divides the pool reservation and never softens enforcement.
func TestApplyUsageDividesOnlyTheReservationByOvercommit(t *testing.T) {
	volume := usageVolume(8<<30, 400, v1alpha1.QuotaModeEnforce)

	applyUsage(volume, 2097152, &VolumeUsage{
		BlockBytes: 1 << 30,
		BlockLimit: 8 << 30,
		InodeCount: 4096,
		InodeLimit: 2097152,
	})

	if got, want := volume.Status.ReservationBytes, int64(2<<30); got != want {
		t.Fatalf("reservationBytes = %d, want %d (8Gi at 400%%)", got, want)
	}
	if got, want := volume.Status.AppliedQuotaBytes, int64(8<<30); got != want {
		t.Fatalf("appliedQuotaBytes = %d, want %d — bhard is always the full request", got, want)
	}
}

// The CRD's Minimum=100/default=100 keeps a live LocalVolume from ever
// reaching this, but applyUsage divides by OvercommitPercent unguarded
// otherwise, and this is a pure function reachable directly from a raw
// struct — including one predating that validation, or from a test. The
// fallback belongs to applyUsage itself, not to a schema it cannot see.
func TestApplyUsageZeroOvercommitFallsBackTo100(t *testing.T) {
	volume := usageVolume(4<<30, 0, v1alpha1.QuotaModeEnforce)

	applyUsage(volume, 1048576, &VolumeUsage{})

	if got, want := volume.Status.ReservationBytes, int64(4<<30); got != want {
		t.Fatalf("reservationBytes = %d, want %d — overcommit 0 must fall back to "+
			"100 (the same as spec.requestedBytes), not divide by zero or leave "+
			"the reservation unset", got, want)
	}
}

// The regression guard for the rating-versus-applied split. In
// Account mode the kernel holds no limits at all, so both applied fields
// read zero — and comparing usage against them would flag every
// Account-mode volume holding a single file, which is exactly the
// backlog the exceeds-request work list is supposed to narrow.
func TestApplyUsageComparesAgainstTheRatingNotTheAppliedLimits(t *testing.T) {
	volume := usageVolume(10<<30, 100, v1alpha1.QuotaModeAccount)

	applyUsage(volume, 2621440, &VolumeUsage{
		BlockBytes: 4 << 30,
		BlockLimit: 0, // Account: nothing applied.
		InodeCount: 21044,
		InodeLimit: 0, // Account: nothing applied.
	})

	if volume.Status.InodeLimit != 2621440 {
		t.Fatalf("inodeLimit = %d, want 2621440 — the rating is published in both modes",
			volume.Status.InodeLimit)
	}
	if volume.Status.AppliedInodeLimit != 0 {
		t.Fatalf("appliedInodeLimit = %d, want 0 — the kernel holds nothing in Account mode",
			volume.Status.AppliedInodeLimit)
	}
	if volume.Status.ExceedsInodeLimit {
		t.Fatal("exceedsInodeLimit is true for 21044 inodes against a rating of 2621440; " +
			"the comparison used appliedInodeLimit (0) instead of inodeLimit")
	}
	if volume.Status.ExceedsBlockLimit {
		t.Fatal("exceedsBlockLimit is true for 4Gi used against a 10Gi request; " +
			"the comparison used appliedQuotaBytes (0) instead of spec.requestedBytes")
	}
	if volume.Status.ExceedsRequest {
		t.Fatal("exceedsRequest is true although neither axis is exceeded")
	}
}

// A second Account-mode guard, needed because the test above cannot
// exclude a plausible near-miss: appliedInodeLimit > 0 && inodesUsed >
// appliedInodeLimit, which mirrors the shape of the correct
// inodeLimit > 0 && inodesUsed > inodeLimit guard closely enough to be
// an easy transcription mistake. In Account mode appliedInodeLimit is
// always 0, so that near-miss's own guard never opens — it reports
// false no matter how far over the rating usage climbs.
func TestApplyUsageFlagsExceedsInodeLimitInAccountModeToo(t *testing.T) {
	volume := usageVolume(10<<30, 100, v1alpha1.QuotaModeAccount)

	applyUsage(volume, 2621440, &VolumeUsage{
		BlockBytes: 1 << 30,
		BlockLimit: 0,       // Account: nothing applied.
		InodeCount: 3000000, // over the 2621440 rating.
		InodeLimit: 0,       // Account: nothing applied.
	})

	if !volume.Status.ExceedsInodeLimit {
		t.Fatal("exceedsInodeLimit is false for 3000000 inodes against a rating of " +
			"2621440; a guard on appliedInodeLimit (0 in Account mode) instead of " +
			"inodeLimit would never fire here, no matter how far over usage climbs")
	}
	if !volume.Status.ExceedsRequest {
		t.Fatal("exceedsRequest is false although exceedsInodeLimit is true")
	}
}

// A volume may exceed on one axis and not the other; the design calls the
// inode-only case the one most likely to surprise people.
func TestApplyUsageFlagsEachAxisIndependently(t *testing.T) {
	cases := []struct {
		name                 string
		requested            int64
		inodeLimit           int64
		usage                VolumeUsage
		wantBlock, wantInode bool
		wantRequest          bool
	}{
		{
			name:       "over on blocks only",
			requested:  1 << 30,
			inodeLimit: 2621440,
			usage:      VolumeUsage{BlockBytes: 47 << 30, InodeCount: 100},
			wantBlock:  true, wantInode: false, wantRequest: true,
		},
		{
			name:       "over on inodes only, bytes healthy",
			requested:  20 << 30,
			inodeLimit: 5242880,
			usage:      VolumeUsage{BlockBytes: 2 << 30, InodeCount: 9400000},
			wantBlock:  false, wantInode: true, wantRequest: true,
		},
		{
			name:       "within both",
			requested:  10 << 30,
			inodeLimit: 2621440,
			usage:      VolumeUsage{BlockBytes: 4 << 30, InodeCount: 21044},
			wantBlock:  false, wantInode: false, wantRequest: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			volume := usageVolume(tc.requested, 100, v1alpha1.QuotaModeEnforce)
			usage := tc.usage
			applyUsage(volume, tc.inodeLimit, &usage)

			if volume.Status.ExceedsBlockLimit != tc.wantBlock {
				t.Errorf("exceedsBlockLimit = %v, want %v", volume.Status.ExceedsBlockLimit, tc.wantBlock)
			}
			if volume.Status.ExceedsInodeLimit != tc.wantInode {
				t.Errorf("exceedsInodeLimit = %v, want %v", volume.Status.ExceedsInodeLimit, tc.wantInode)
			}
			if volume.Status.ExceedsRequest != tc.wantRequest {
				t.Errorf("exceedsRequest = %v, want %v", volume.Status.ExceedsRequest, tc.wantRequest)
			}
		})
	}
}

// The uncached APIReader.List in nextProjectID is
// load-bearing: a cached List can lag behind another volume's status
// update, and two volumes that both list before either's ID has landed
// allocate the same one — a collision FS_IOC_FSGETXATTR cannot detect,
// because it finds exactly what status says on both directories.
func TestNextProjectIDReadsThroughTheUncachedReader(t *testing.T) {
	scheme := newTestScheme(t)

	neighbour := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-neighbour"},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "worker-07", PoolName: "default", Path: "/mnt/pool/pvc-neighbour",
		},
		Status: v1alpha1.LocalVolumeStatus{ProjectID: 5000},
	}
	target := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-target"},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "worker-07", PoolName: "default", Path: "/mnt/pool/pvc-target",
		},
	}

	// The apiserver's view: the neighbour's status update has landed.
	fresh := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(neighbour.DeepCopy(), target.DeepCopy()).
		WithStatusSubresource(&v1alpha1.LocalVolume{}).
		Build()
	// The informer's view: it has not.
	stale := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(target.DeepCopy()).
		WithStatusSubresource(&v1alpha1.LocalVolume{}).
		Build()

	// Without this the test could pass for the wrong reason: a fake client
	// that dropped the seeded status would leave the neighbour holding no
	// ID in either view, and 5000 would be genuinely free.
	var seeded v1alpha1.LocalVolume
	if err := fresh.Get(context.Background(),
		client.ObjectKey{Name: "pvc-neighbour"}, &seeded); err != nil {
		t.Fatalf("reading the seeded neighbour: %v", err)
	}
	if seeded.Status.ProjectID != 5000 {
		t.Fatalf("the fixture did not commit the neighbour's allocation: "+
			"projectID = %d, want 5000", seeded.Status.ProjectID)
	}

	r := &VolumeReconciler{Client: stale, APIReader: fresh, FS: newFakeVolumeFilesystem()}
	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: v1alpha1.LocalVolumePoolSpec{
			ProjectIDRange: v1alpha1.ProjectIDRange{Start: 5000, End: 5099},
		},
	}

	id, err := r.nextProjectID(context.Background(), target, pool)
	if err != nil {
		t.Fatalf("nextProjectID: %v", err)
	}
	if id != 5001 {
		t.Fatalf("allocated project ID %d, want 5001; 5000 is committed to "+
			"pvc-neighbour and only the uncached reader can see it. Allocating "+
			"5000 means the allocation read through the cached Client, and two "+
			"volumes would silently share one quota", id)
	}
}

// TestEvaluateAgreesWithApplyUsageOnExceedsRequest pins an equivalence
// nothing in the type system can enforce and that a future edit to
// either side would break in silence.
func TestEvaluateAgreesWithApplyUsageOnExceedsRequest(t *testing.T) {
	cases := []struct {
		name           string
		usedBytes      int64
		inodesUsed     int64
		requestedBytes int64
		inodeLimit     int64
	}{
		{"both well under", 1 << 20, 100, 1 << 30, 8192},
		{"blocks over, inodes under", 2 << 30, 100, 1 << 30, 8192},
		{"blocks under, inodes over", 1 << 20, 9000, 1 << 30, 8192},
		{"both over", 2 << 30, 9000, 1 << 30, 8192},

		// The boundary, on each axis separately. Both predicates are
		// strictly greater-than: a volume sitting EXACTLY on its request
		// is legal under bhard, and refusing there would make it
		// permanently un-enforceable.
		{"exactly on the byte request", 1 << 30, 100, 1 << 30, 8192},
		{"one byte over the request", (1 << 30) + 1, 100, 1 << 30, 8192},
		{"exactly on the inode rating", 1 << 20, 8192, 1 << 30, 8192},
		{"one inode over the rating", 1 << 20, 8193, 1 << 30, 8192},

		// The zero-rating row. BOTH sides must read a zero inode limit
		// as "no constraint" rather than "constrained to zero", or
		// applyUsage would flag every Account-mode volume holding a
		// single file and the work list would select the entire
		// adopted backlog.
		{"zero rating, inodes far above it", 1 << 20, 1 << 20, 1 << 30, 0},
		{"zero rating and bytes over", 2 << 30, 1 << 20, 1 << 30, 0},

		// Empty volume, which must exceed nothing on either side.
		{"nothing used at all", 0, 0, 1 << 30, 8192},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			volume := usageVolume(testCase.requestedBytes, 100, v1alpha1.QuotaModeEnforce)
			applyUsage(volume, testCase.inodeLimit, &VolumeUsage{
				BlockBytes: uint64(testCase.usedBytes),
				InodeCount: uint64(testCase.inodesUsed),
			})

			verdict := enforcement.Evaluate(
				enforcement.Usage{
					Bytes:    testCase.usedBytes,
					Inodes:   testCase.inodesUsed,
					Complete: true,
					Known:    true,
				},
				enforcement.Limits{Bytes: testCase.requestedBytes, Inodes: testCase.inodeLimit},
			)

			if volume.Status.ExceedsRequest == verdict.Allowed() {
				t.Fatalf("applyUsage says exceedsRequest=%v while Evaluate says allowed=%v "+
					"(refusal %q). These two predicates are the same rule written twice: "+
					"the preflight work list is selected by the first and refused by the second, "+
					"so a disagreement means an operator burns down a list that does not "+
					"match what the node will actually do",
					volume.Status.ExceedsRequest, verdict.Allowed(), verdict.Refusal)
			}

			// Axis by axis, not just the disjunction. A pair of
			// compensating errors -- one axis too strict, the other too
			// loose -- would satisfy the check above on rows where both
			// fire.
			blockRefused := verdict.Refusal == enforcement.RefusalUsageExceedsRequest
			if volume.Status.ExceedsBlockLimit && !blockRefused {
				t.Errorf("applyUsage flagged the BLOCK axis but Evaluate refused with %q",
					verdict.Refusal)
			}
			inodeRefused := verdict.Refusal == enforcement.RefusalUsageExceedsInodeRating
			if volume.Status.ExceedsInodeLimit && !volume.Status.ExceedsBlockLimit && !inodeRefused {
				t.Errorf("applyUsage flagged the INODE axis alone but Evaluate refused "+
					"with %q", verdict.Refusal)
			}
		})
	}
}
