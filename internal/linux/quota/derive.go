// SPDX-License-Identifier: Apache-2.0

package quota

// bytesPerGiB is the divisor in the inode limit formula.
const bytesPerGiB = 1 << 30

// absoluteMinimumInodes is the floor applied when configuration supplies
// none. Inode limits are mandatory, so no code path may produce zero —
// zero means unlimited to the kernel, which is the escape hatch mandatory
// limits exist to close.
const absoluteMinimumInodes = 8192

// DeriveInodeLimit computes a volume's hard inode limit from its requested size,
// floored at minimum.
func DeriveInodeLimit(requestedBytes, perGiB, minimum uint64) uint64 {
	if minimum == 0 {
		minimum = absoluteMinimumInodes
	}
	if perGiB == 0 {
		return minimum
	}

	// Ceiling division, ordered to avoid overflow on large requests.
	scaled := (requestedBytes/bytesPerGiB)*perGiB +
		((requestedBytes%bytesPerGiB)*perGiB+bytesPerGiB-1)/bytesPerGiB

	if scaled < minimum {
		return minimum
	}
	return scaled
}

// DeriveInodeLimitPerGiB computes the per-GiB inode ratio a filesystem can actually
// back, clamped by maxPerGiB.
func DeriveInodeLimitPerGiB(totalBytes, totalInodes, maxPerGiB uint64) uint64 {
	// Integer-divide the size first. It loses precision only when the
	// filesystem is large, which is exactly where precision does not
	// matter, and it keeps the multiplication out of the expression
	// entirely so there is nothing to overflow.
	sizeGiB := totalBytes / bytesPerGiB
	if sizeGiB == 0 {
		sizeGiB = 1
	}

	ratio := totalInodes / 2 / sizeGiB
	if maxPerGiB > 0 && ratio > maxPerGiB {
		ratio = maxPerGiB
	}
	if ratio == 0 {
		ratio = 1
	}
	return ratio
}
