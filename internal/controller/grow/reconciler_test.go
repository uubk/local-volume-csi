// SPDX-License-Identifier: Apache-2.0

package grow

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
)

const gib = 1 << 30

// poolStatusBacking is a published PoolStatus whose RAW FACTS back
// rawRatio inodes per GiB (totalInodes / 2 / sizeGiB == rawRatio) while
// advertising `snapshot` as the resolved ratio the node last computed.
// Passing two different numbers is what models the window between a pool
// spec edit and the node's next 60 s pass.
func poolStatusBacking(rawRatio, snapshot int64) *v1alpha1.PoolStatus {
	const sizeGiB = 1024
	return &v1alpha1.PoolStatus{
		TotalBytes:                sizeGiB * gib,
		InodesTotal:               rawRatio * 2 * sizeGiB,
		EffectiveInodeLimitPerGiB: snapshot,
	}
}

// TestGrowHeadroomBytes is the property table for headroom: usage just below a GiB
// boundary, exactly on one, just above, and
// a volume that already fits (zero/near-zero usage). The exact-boundary
// row is the discriminating one -- a bare round-up-to-the-next-GiB
// returns the boundary value UNCHANGED there, which is precisely the
// "grown to exactly usedBytes" defect the margin exists to prevent.
func TestGrowHeadroomBytes(t *testing.T) {
	tests := []struct {
		name string
		used int64
		want int64
	}{
		{"just below a GiB boundary", gib - 1, 2 * gib},
		{"exactly on a GiB boundary", gib, 2 * gib},
		{"just above a GiB boundary", gib + 1, 3 * gib},
		{"already fitting: zero usage", 0, gib},
		{"a few bytes: rounds up to the first boundary, plus margin", 1024, 2 * gib},
		{"exactly on a ten-GiB boundary", 10 * gib, 11 * gib},
		{"negative usage clamps to zero", -5, gib},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GrowHeadroomBytes(tc.used)
			if got != tc.want {
				t.Fatalf("GrowHeadroomBytes(%d) = %d, want %d", tc.used, got, tc.want)
			}
		})
	}
}

// TestGrowHeadroomBytesAlwaysLeavesMargin pins the INVARIANT rather than
// the rounding constant: for every usage value, including every offset
// around every GiB boundary out to 4 GiB and again around two much
// larger boundaries, GrowHeadroomBytes(used) > used by a real margin.
// This is what a bare round-up-to-the-next-GiB fails, exactly at the
// exact-multiple boundary -- so this test would catch a regression to
// that simpler, wrong implementation even where the table above happened
// to miss the specific boundary it landed on.
func TestGrowHeadroomBytesAlwaysLeavesMargin(t *testing.T) {
	var probes []int64
	for unit := int64(0); unit <= 4; unit++ {
		base := unit * gib
		for _, delta := range []int64{-2, -1, 0, 1, 2} {
			if v := base + delta; v >= 0 {
				probes = append(probes, v)
			}
		}
	}
	for _, boundary := range []int64{100 * gib, 10000 * gib} {
		probes = append(probes, boundary-1, boundary, boundary+1)
	}

	for _, used := range probes {
		target := GrowHeadroomBytes(used)
		if target <= used {
			t.Fatalf("GrowHeadroomBytes(%d) = %d; invariant usedBytes < requestedBytes violated "+
				"at this boundary", used, target)
		}
		if margin := target - used; margin < byteMarginUnit {
			// Not load-bearing for correctness (any positive margin
			// satisfies usedBytes <= requestedBytes) but pins the CHOICE:
			// the margin should never degrade to near-nothing right at a
			// boundary, which is what motivates adding a whole extra
			// unit rather than a fraction of one.
			t.Fatalf("GrowHeadroomBytes(%d) = %d; margin %d is below one full unit (%d)",
				used, target, margin, byteMarginUnit)
		}
	}
}

// TestGrowHeadroomInodes is GrowHeadroomBytes' table, restated at the
// inode unit.
func TestGrowHeadroomInodes(t *testing.T) {
	tests := []struct {
		name string
		used int64
		want int64
	}{
		{"just below the unit boundary", inodeMarginUnit - 1, 2 * inodeMarginUnit},
		{"exactly on the unit boundary", inodeMarginUnit, 2 * inodeMarginUnit},
		{"just above the unit boundary", inodeMarginUnit + 1, 3 * inodeMarginUnit},
		{"already fitting: zero usage", 0, inodeMarginUnit},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GrowHeadroomInodes(tc.used)
			if got != tc.want {
				t.Fatalf("GrowHeadroomInodes(%d) = %d, want %d", tc.used, got, tc.want)
			}
		})
	}
}

// TestRequiredInodeRatioCoversTargetRegardlessOfMinimum covers a volume whose inode
// pressure still needs the ratio raised even after the byte growth. It checks
// the invariant against the REAL quota.DeriveInodeLimit -- the same
// external-authority-over-our-own-comments discipline -- rather than a second copy
// of the formula that could drift with this one and discriminate
// nothing.
func TestRequiredInodeRatioCoversTargetRegardlessOfMinimum(t *testing.T) {
	cases := []struct {
		name           string
		requestedBytes int64
		targetInodes   int64
	}{
		{"small volume, modest pressure", gib, 50_000},
		{"large volume, heavy pressure", 100 * gib, 50_000_000},
		{"requestedBytes not a multiple of GiB", gib + 12345, 300_000},
		{"targetInodes exactly divides requestedBytes/GiB", 4 * gib, 4 * 65536},
		{"targetInodes one above an exact division", 4 * gib, 4*65536 + 1},
		{"tiny requestedBytes, large target", 4096, 1_000_000},
	}
	minimums := []uint64{0, 1, 8192, 1_000_000}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ratio := RequiredInodeRatio(tc.requestedBytes, tc.targetInodes)
			if ratio <= 0 {
				t.Fatalf("RequiredInodeRatio(%d, %d) = %d, want > 0",
					tc.requestedBytes, tc.targetInodes, ratio)
			}
			for _, minimum := range minimums {
				got := quota.DeriveInodeLimit(uint64(tc.requestedBytes), uint64(ratio), minimum)
				if int64(got) < tc.targetInodes {
					t.Fatalf("quota.DeriveInodeLimit(%d, ratio=%d, minimum=%d) = %d, want >= "+
						"targetInodes %d -- RequiredInodeRatio's guarantee does not hold",
						tc.requestedBytes, ratio, minimum, got, tc.targetInodes)
				}
			}
		})
	}
}

// TestRequiredInodeRatioZeroOnDegenerateInputs pins the sentinel a caller
// (Reconcile) relies on to mean "no override needed": a non-positive
// requestedBytes or targetInodes is not a real target to solve for.
func TestRequiredInodeRatioZeroOnDegenerateInputs(t *testing.T) {
	tests := []struct {
		name                         string
		requestedBytes, targetInodes int64
	}{
		{"zero requestedBytes", 0, 100},
		{"zero targetInodes", gib, 0},
		{"negative targetInodes", gib, -5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RequiredInodeRatio(tc.requestedBytes, tc.targetInodes); got != 0 {
				t.Fatalf("RequiredInodeRatio(%d, %d) = %d, want 0",
					tc.requestedBytes, tc.targetInodes, got)
			}
		})
	}
}

func TestInForceInodeRatio(t *testing.T) {
	tests := []struct {
		name       string
		volume     v1alpha1.LocalVolume
		pool       v1alpha1.LocalVolumePool
		nodeStatus *v1alpha1.PoolStatus
		wantRatio  int64
		wantExact  bool
	}{
		{
			name:      "explicit volume ratio, no pool max set",
			volume:    v1alpha1.LocalVolume{Spec: v1alpha1.LocalVolumeSpec{InodeLimitPerGiB: 50_000}},
			pool:      v1alpha1.LocalVolumePool{},
			wantRatio: 50_000,
			wantExact: true,
		},
		{
			// Returning this RAW cites a CEL rule that in fact constrains only the pool's
			// own two fields against each other and says nothing about
			// a volume's. The node clamps a volume's own ratio too
			// (volumeInodeRatio in internal/node/agent/capacity.go).
			name:   "explicit volume ratio EXCEEDS the pool's max -- must clamp",
			volume: v1alpha1.LocalVolume{Spec: v1alpha1.LocalVolumeSpec{InodeLimitPerGiB: 500_000}},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262_144},
			},
			wantRatio: 262_144,
			wantExact: true,
		},
		{
			name:   "explicit volume ratio UNDER the pool's max -- no clamp needed",
			volume: v1alpha1.LocalVolume{Spec: v1alpha1.LocalVolumeSpec{InodeLimitPerGiB: 100_000}},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262_144},
			},
			wantRatio: 100_000,
			wantExact: true,
		},
		{
			name:       "no volume ratio -- re-derive from the node's published facts",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{},
			nodeStatus: poolStatusBacking(2_000, 2_000),
			wantRatio:  2_000,
			wantExact:  true,
		},
		{
			// The whole point of reading the published ratio: this is exactly the
			// scenario that broke the reconstruction approach (a coincidence, or a
			// genuine floor bind, in status.inodeLimit's relationship to
			// the pool's minimum) -- and it is not even representable
			// here any more, because this function never looks at
			// status.inodeLimit at all. Only the published ratio
			// matters.
			name:       "no volume ratio, derived ratio happens to be small (would have coincided with a floor under the old design)",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{Spec: v1alpha1.LocalVolumePoolSpec{MinInodesPerVolume: 8192}},
			nodeStatus: poolStatusBacking(2_000, 2_000),
			wantRatio:  2_000,
			wantExact:  true,
		},
		{
			name:       "no volume ratio, node has not published for this pool at all",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{},
			nodeStatus: nil,
			wantRatio:  0,
			wantExact:  false,
		},
		{
			// The direction a clamp cannot fix. The node published while
			// maxInodeLimitPerGiB was 20000, so
			// its snapshot (20000) UNDERSTATES what it will apply now
			// that the max has been raised to 262144.
			name:       "max RAISED since the node published: the snapshot understates, the facts do not",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262_144}},
			nodeStatus: poolStatusBacking(200_000, 20_000),
			wantRatio:  200_000,
			wantExact:  true,
		},
		{
			// The snapshot came from the EXPLICIT pool branch (ratio 100000);
			// the field has since been removed,
			// which is legal, and the node's next pass will take the
			// DERIVED branch.
			name:       "pool ratio REMOVED since the node published: the snapshot is from a branch no longer taken",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 262_144}},
			nodeStatus: poolStatusBacking(2_000, 100_000),
			wantRatio:  2_000,
			wantExact:  true,
		},
		{
			// PoolStatusFor returns before setting TotalBytes,
			// InodesTotal AND EffectiveInodeLimitPerGiB when facts ==
			// nil, so absence is still absence -- now detected on the
			// facts this branch actually consumes rather than on the
			// snapshot it no longer reads.
			name:       "node published a PoolStatus entry, but could not Inspect the filesystem",
			volume:     v1alpha1.LocalVolume{},
			pool:       v1alpha1.LocalVolumePool{},
			nodeStatus: &v1alpha1.PoolStatus{AllocatableBytes: 1 << 40},
			wantRatio:  0,
			wantExact:  false,
		},
		{
			// The published field is the node's snapshot as of its last pass
			// (a 60 s resync), so an admin
			// who has just raised the pool's own ratio is read STALE
			// through it.
			name:   "pool's own ratio was just raised; the node still advertises the old one",
			volume: v1alpha1.LocalVolume{},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{InodeLimitPerGiB: 100_000, MaxInodeLimitPerGiB: 262_144},
			},
			nodeStatus: &v1alpha1.PoolStatus{EffectiveInodeLimitPerGiB: 2_000},
			wantRatio:  100_000,
			wantExact:  true,
		},
		{
			// An explicit pool ratio needs no node at all, so absence
			// is no obstacle on this branch -- only the DERIVED branch
			// genuinely depends on a node-local statfs read.
			name:   "pool's own ratio set, node has published nothing",
			volume: v1alpha1.LocalVolume{},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{InodeLimitPerGiB: 40_000, MaxInodeLimitPerGiB: 262_144},
			},
			nodeStatus: nil,
			wantRatio:  40_000,
			wantExact:  true,
		},
		{
			// effectiveInodeRatio substitutes inodeRatioCeiling for an
			// UNSET maxInodeLimitPerGiB before clamping a pool's own
			// ratio -- unlike the volume branch above, which applies no
			// ceiling at all. (The CRD defaults max to 262144, so an
			// unset one really only occurs on a bare in-memory object
			// like this.)
			name:   "pool ratio above the derivation ceiling with no max set -- clamped to 262144",
			volume: v1alpha1.LocalVolume{},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{InodeLimitPerGiB: 500_000},
			},
			wantRatio: 262_144,
			wantExact: true,
		},
		{
			// maxInodeLimitPerGiB can be LOWERED below an already-published
			// value: the CEL rule constrains
			// it only against the pool's OWN inodeLimitPerGiB, which is
			// unset here.
			name:   "facts back more than a lowered pool max allows -- the derivation's own ceiling applies",
			volume: v1alpha1.LocalVolume{},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 20_000},
			},
			nodeStatus: poolStatusBacking(200_000, 200_000),
			wantRatio:  20_000,
			wantExact:  true,
		},
		{
			// The 262144 ceiling bounds the DERIVATION regardless of how
			// high maxInodeLimitPerGiB is -- spec 7.1's three-way
			// minimum, which effectiveInodeRatio applies by clamping
			// maxPerGiB against the ceiling before deriving.
			name:   "facts back more than the 262144 ceiling, with a generous max",
			volume: v1alpha1.LocalVolume{},
			pool: v1alpha1.LocalVolumePool{
				Spec: v1alpha1.LocalVolumePoolSpec{MaxInodeLimitPerGiB: 2_000_000},
			},
			nodeStatus: poolStatusBacking(500_000, 500_000),
			wantRatio:  262_144,
			wantExact:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ratio, exact := InForceInodeRatio(&tc.volume, &tc.pool, tc.nodeStatus)
			if ratio != tc.wantRatio || exact != tc.wantExact {
				t.Fatalf("InForceInodeRatio(...) = (%d, %v), want (%d, %v)",
					ratio, exact, tc.wantRatio, tc.wantExact)
			}
		})
	}
}

func TestProjectedInodeRating(t *testing.T) {
	tests := []struct {
		name        string
		ratio       int64
		targetBytes int64
		want        int64
	}{
		{"one GiB, exact ratio", 1000, gib, 1000},
		{"six GiB, exact multiple", 1000, 6 * gib, 6000},
		{"non-exact GiB fraction rounds up", 1000, gib + 1, 1001},
		{"zero ratio is degenerate", 0, gib, 0},
		{"negative ratio is degenerate", -5, gib, 0},
		{"zero targetBytes is degenerate", 1000, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ProjectedInodeRating(tc.ratio, tc.targetBytes)
			if got != tc.want {
				t.Fatalf("ProjectedInodeRating(%d, %d) = %d, want %d", tc.ratio, tc.targetBytes, got, tc.want)
			}
		})
	}
}

// TestProjectedInodeRatingMatchesTheRealFormulaExactly confirms, against
// the real quota.DeriveInodeLimit, the claim ProjectedInodeRating's own
// doc comment makes: for an EXACT ratio, this function computes the
// identical mathematical quantity as DeriveInodeLimit's second term, not
// merely a close estimate of it -- which is what makes growInodeRatio's
// skip decision sound rather than "sound on the cases tested so far"
// rather than only on the cases tested so far.
func TestProjectedInodeRatingMatchesTheRealFormulaExactly(t *testing.T) {
	cases := []struct {
		ratio, bytes int64
	}{
		{262_144, 6 * gib},
		{40_000, 6 * gib},
		{2_000, 6 * gib},
		{1, gib + 1},
		{333_654, 6 * gib},
		{1_572_864, 1000 * gib},
	}
	for _, tc := range cases {
		projected := ProjectedInodeRating(tc.ratio, tc.bytes)
		// minimum=1 keeps DeriveInodeLimit's floor from ever binding in
		// this comparison, isolating its second (ceiling) term -- the
		// only part ProjectedInodeRating claims to compute.
		real := quota.DeriveInodeLimit(uint64(tc.bytes), uint64(tc.ratio), 1)
		if int64(real) != projected {
			t.Fatalf("ratio=%d bytes=%d: ProjectedInodeRating=%d, quota.DeriveInodeLimit's ceiling "+
				"term=%d -- these must be IDENTICAL, not merely close, for the skip decision to be "+
				"sound", tc.ratio, tc.bytes, projected, real)
		}
	}
}

// TestRequiredInodeRatioAlwaysClearsItsOwnProjection pins the invariant that made
// growInodeRatio's old floor guard dead code, so deleting the branch does not
// delete the reasoning with it.
func TestRequiredInodeRatioAlwaysClearsItsOwnProjection(t *testing.T) {
	byteProbes := []int64{gib, gib + 1, 2 * gib, 6 * gib, 6*gib - 1, 100 * gib, 1000 * gib}
	inodeProbes := []int64{1, 1023, 1024, 8192, 21504, 240_000, 301_056, 501_760, 5_001_216}

	for _, bytes := range byteProbes {
		for _, target := range inodeProbes {
			candidate := RequiredInodeRatio(bytes, target)
			if got := ProjectedInodeRating(candidate, bytes); got < target {
				t.Fatalf("RequiredInodeRatio(%d, %d) = %d, whose projection is %d -- BELOW the "+
					"target it was computed for", bytes, target, candidate, got)
			}
			// Monotonicity in the ratio, which is the other half of the
			// deadness argument: a ratio at or above the candidate
			// projects at least as high, so known >= candidate would
			// have cleared the target and returned at the skip.
			for _, higher := range []int64{candidate, candidate + 1, candidate * 2} {
				if got := ProjectedInodeRating(higher, bytes); got < ProjectedInodeRating(candidate, bytes) {
					t.Fatalf("ProjectedInodeRating is not monotonic at bytes=%d: ratio %d projects "+
						"to %d, below ratio %d's %d", bytes, higher, got, candidate,
						ProjectedInodeRating(candidate, bytes))
				}
			}
		}
	}
}

// TestPoolAndNodeStatusReportsAnApiserverFailureAsAnError: a failure to LOOK is not
// a finding.
func TestPoolAndNodeStatusReportsAnApiserverFailureAsAnError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}

	volume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "vol-apiserver-down",
			Labels: map[string]string{enforcement.Label: string(enforcement.PolicyGrowToActual)},
		},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "node-a", PoolName: "pool-a", RequestedBytes: gib,
			QuotaMode: v1alpha1.QuotaModeAccount, Provenance: v1alpha1.ProvenanceAdopted,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase: v1alpha1.VolumePhaseReady, ProjectID: 12345,
			UsedBytes: 5 * gib, InodesUsed: 20_000, InodeLimit: 8_192,
		},
	}
	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
		Spec:       v1alpha1.LocalVolumePoolSpec{Path: "/pool-a", MaxInodeLimitPerGiB: 262_144},
	}

	listFailure := errors.New("etcdserver: request timed out")
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(volume, pool).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.NodeList); ok {
					return listFailure
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()

	recorder := record.NewFakeRecorder(8)
	r := &Reconciler{Client: c, APIReader: c, Recorder: recorder}

	_, err := r.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: client.ObjectKey{Name: volume.Name}})
	if err == nil {
		t.Fatal("Reconcile returned no error while the apiserver refused the node List: an " +
			"apiserver failure must not be reported as an absence")
	}
	if !errors.Is(err, listFailure) {
		t.Fatalf("Reconcile returned %v, which does not wrap the underlying List failure", err)
	}

	select {
	case event := <-recorder.Events:
		t.Fatalf("an event fired on an apiserver failure: %q. The absence event in particular "+
			"asserts something false about the node's published status", event)
	default:
	}
}

// TestDerivedInodeRatioMatchesTheRealFormula holds this package's
// transcription of quota.DeriveInodeLimitPerGiB against the real thing.
func TestDerivedInodeRatioMatchesTheRealFormula(t *testing.T) {
	byteProbes := []int64{
		0, 1, gib - 1, gib, gib + 1, 100 * gib, 1024 * gib, 4096 * gib, 100_000 * gib,
	}
	inodeProbes := []int64{0, 1, 2, 8192, 1_000_000, 409_600_000, 1 << 40}
	ceilingProbes := []int64{1, 8192, 20_000, 262_144, 2_000_000}

	checked := 0
	for _, bytes := range byteProbes {
		for _, inodes := range inodeProbes {
			for _, ceiling := range ceilingProbes {
				mine := derivedInodeRatio(bytes, inodes, ceiling)
				real := int64(quota.DeriveInodeLimitPerGiB(uint64(bytes), uint64(inodes), uint64(ceiling)))
				if mine != real {
					t.Fatalf("derivedInodeRatio(%d, %d, %d) = %d, want node quota ratio %d", bytes, inodes, ceiling, mine, real)
				}
				checked++
			}
		}
	}
	t.Logf("derivedInodeRatio matches quota.DeriveInodeLimitPerGiB on all %d probes", checked)
}

// TestPoolIsReadThroughTheAPIReaderNotTheInformer is C2.
func TestPoolIsReadThroughTheAPIReaderNotTheInformer(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("api scheme: %v", err)
	}

	poolWithMax := func(max int64) *v1alpha1.LocalVolumePool {
		return &v1alpha1.LocalVolumePool{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-a"},
			Spec: v1alpha1.LocalVolumePoolSpec{
				Path: "/pool-a", MaxInodeLimitPerGiB: max, MinInodesPerVolume: 8192,
			},
		}
	}
	volume := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "vol-pool-just-patched",
			Labels: map[string]string{enforcement.Label: string(enforcement.PolicyGrowToActual)},
		},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: "node-a", PoolName: "pool-a", RequestedBytes: gib,
			QuotaMode: v1alpha1.QuotaModeAccount, Provenance: v1alpha1.ProvenanceAdopted,
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase: v1alpha1.VolumePhaseReady, ProjectID: 12345,
			UsedBytes: 5 * gib, InodesUsed: 500_000, InodeLimit: 20_000,
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node-a", Labels: map[string]string{"kubernetes.io/hostname": "node-a"},
	}}
	facts := poolStatusBacking(200_000, 200_000)
	facts.Name = "pool-a"
	published := &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status:     v1alpha1.LocalVolumeNodeStatus{Pools: []v1alpha1.PoolStatus{*facts}},
	}

	// The informer is one edit behind; the apiserver has the patch.
	cached := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(volume.DeepCopy(), poolWithMax(20_000), node, published).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(volume.DeepCopy(), poolWithMax(262_144)).Build()

	recorder := record.NewFakeRecorder(8)
	r := &Reconciler{Client: cached, APIReader: live, Recorder: recorder}

	if _, err := r.Reconcile(context.Background(),
		reconcile.Request{NamespacedName: client.ObjectKey{Name: volume.Name}}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var after v1alpha1.LocalVolume
	if err := cached.Get(context.Background(), client.ObjectKey{Name: volume.Name}, &after); err != nil {
		t.Fatalf("reading the volume back: %v", err)
	}
	if after.Spec.RequestedBytes <= volume.Status.UsedBytes {
		t.Fatalf("requestedBytes = %d, want > usedBytes %d: reading the pool through the lagging "+
			"informer sees the pre-patch max (20000), finds the required ratio (83627) above it, "+
			"and refuses a transition the apiserver's own copy of the pool already permits",
			after.Spec.RequestedBytes, volume.Status.UsedBytes)
	}
	if after.Spec.InodeLimitPerGiB != 0 {
		t.Fatalf("inodeLimitPerGiB = %d, want 0: under the patched max the facts' own 200000/GiB "+
			"stands and the byte grow alone covers the target", after.Spec.InodeLimitPerGiB)
	}
	if _, present := after.Labels[enforcement.Label]; present {
		t.Fatalf("enforcement label still present: %v", after.Labels)
	}

	for {
		select {
		case event := <-recorder.Events:
			if containsAny(event, "20000", "83627", "maxInodeLimitPerGiB") {
				t.Fatalf("a clamp refusal fired against the STALE cached pool: %q", event)
			}
		default:
			return
		}
	}
}

func containsAny(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}
