// SPDX-License-Identifier: Apache-2.0

package quota

import "testing"

const gib = 1 << 30

func TestDeriveInodeLimit(t *testing.T) {
	tests := []struct {
		name           string
		requestedBytes uint64
		perGiB         uint64
		minimum        uint64
		want           uint64
	}{
		{"10GiB at default ratio", 10 * gib, 262144, 8192, 2621440},
		{"1GiB at default ratio", gib, 262144, 8192, 262144},
		{"small volume floored", 100 << 20, 262144, 8192, 25600},
		{"tiny volume hits floor", 1 << 20, 262144, 8192, 8192},
		{"partial GiB rounds up", gib + 1, 262144, 8192, 262145},
		{"zero request still floored", 0, 262144, 8192, 8192},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveInodeLimit(tc.requestedBytes, tc.perGiB, tc.minimum)
			if got != tc.want {
				t.Errorf("DeriveInodeLimit(%d, %d, %d) = %d, want %d",
					tc.requestedBytes, tc.perGiB, tc.minimum, got, tc.want)
			}
		})
	}
}

// The limit is never zero: an unlimited inode budget is exactly the escape
// hatch mandatory inode limits close.
func TestDeriveInodeLimitNeverReturnsZero(t *testing.T) {
	if got := DeriveInodeLimit(0, 0, 0); got == 0 {
		t.Error("derivation must never yield an unlimited inode budget")
	}
}

// The measured values, and the ceiling that makes the
// small-filesystem case reproduce the old constant exactly.
func TestDeriveInodeLimitPerGiB(t *testing.T) {
	const ceiling = 262144

	tests := []struct {
		name        string
		totalBytes  uint64
		totalInodes uint64
		maxPerGiB   uint64
		want        uint64
	}{
		{
			// 512 GiB at imaxpct=25. 268435456/2/512 = 262144 — the old
			// hardcoded default, reproduced exactly. This equality is the
			// whole justification for the /2: the constant was never
			// independent, it was this policy pinned to one mkfs tier.
			name:        "512GiB imaxpct=25 reproduces the old constant",
			totalBytes:  512 << 30,
			totalInodes: 268435456,
			maxPerGiB:   ceiling,
			want:        262144,
		},
		{
			// 1.5 TiB at imaxpct=5. 161061248/2/1536 = 52428.
			name:        "1.5TiB imaxpct=5 derives down",
			totalBytes:  1536 << 30,
			totalInodes: 161061248,
			maxPerGiB:   ceiling,
			want:        52428,
		},
		{
			// A 2 TiB filesystem built with an explicit -i maxpct=25 has
			// the inodes to back the full ratio. A size-threshold rule
			// would wrongly throttle it; asking f_files does not.
			name:        "2TiB with explicit maxpct=25 is not throttled",
			totalBytes:  2048 << 30,
			totalInodes: 1073741824,
			maxPerGiB:   ceiling,
			want:        262144,
		},
		{
			// A tiny filesystem reports a huge inodes-per-GiB ratio. The
			// ceiling is what stops it: beyond one inode per 4 KiB block,
			// files must be smaller than a block.
			name:        "ceiling caps a small filesystem",
			totalBytes:  1 << 30,
			totalInodes: 100000000,
			maxPerGiB:   ceiling,
			want:        262144,
		},
		{
			// maxInodeLimitPerGiB clamps the derived value too, not just
			// StorageClass overrides.
			name:        "maxPerGiB clamps below the ceiling",
			totalBytes:  512 << 30,
			totalInodes: 268435456,
			maxPerGiB:   1024,
			want:        1024,
		},
		{
			// Sub-GiB filesystems must not divide by zero.
			name:        "sub-GiB filesystem does not divide by zero",
			totalBytes:  100 << 20,
			totalInodes: 51200,
			maxPerGiB:   ceiling,
			want:        25600,
		},
		{
			// Never zero: zero means unlimited to the kernel.
			name:        "pathological input floors at 1",
			totalBytes:  1024 << 30,
			totalInodes: 1,
			maxPerGiB:   ceiling,
			want:        1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveInodeLimitPerGiB(tc.totalBytes, tc.totalInodes, tc.maxPerGiB)
			if got != tc.want {
				t.Errorf("DeriveInodeLimitPerGiB(%d, %d, %d) = %d, want %d",
					tc.totalBytes, tc.totalInodes, tc.maxPerGiB, got, tc.want)
			}
		})
	}
}

// Sweeping density as well as size is what makes this a property test
// rather than one case repeated 13 times. The tiers bracket both
// boundaries: 2000000 forces the ceiling clamp, 1 forces the floor.
func TestDeriveInodeLimitPerGiBHoldsAcrossDensities(t *testing.T) {
	const ceiling = 262144

	// inodes per GiB. 20971/104857/524288 are the imaxpct 1/5/25 tiers;
	// the outer two are synthetic, chosen to reach the guards.
	densities := []uint64{1, 20971, 104857, 524288, 2000000}

	for _, perGiB := range densities {
		for sizeGiB := uint64(1); sizeGiB <= 4096; sizeGiB *= 2 {
			totalBytes := sizeGiB << 30
			totalInodes := sizeGiB * perGiB

			ratio := DeriveInodeLimitPerGiB(totalBytes, totalInodes, ceiling)

			if ratio == 0 {
				t.Errorf("perGiB=%d sizeGiB=%d: ratio is 0; zero means unlimited to the kernel",
					perGiB, sizeGiB)
			}
			if ratio > ceiling {
				t.Errorf("perGiB=%d sizeGiB=%d: ratio %d exceeds the ceiling %d",
					perGiB, sizeGiB, ratio, ceiling)
			}
			if fullSubscription := ratio * sizeGiB; fullSubscription > totalInodes {
				t.Errorf("perGiB=%d sizeGiB=%d: full subscription needs %d inodes, filesystem has %d",
					perGiB, sizeGiB, fullSubscription, totalInodes)
			}
		}
	}
}

// Note: perGiB=0 is not tested. At zero inodes the floor returns 1 while the
// filesystem has none, so the non-oversubscription assertion would correctly
// fail. That is the designed behaviour — never return 0 — not a bug.
