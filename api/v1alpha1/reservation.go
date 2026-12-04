// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "math/bits"

// ReservationFor is what a volume books against its pool: requestedBytes * 100 /
// overcommitPercent. Overcommit never softens enforcement — bhard is always
// requestedBytes — and pool accounting sums reservations, never requests.
func ReservationFor(requestedBytes int64, overcommitPercent int32) int64 {
	if overcommitPercent < 100 {
		overcommitPercent = 100
	}
	if requestedBytes <= 0 {
		return 0
	}

	// requestedBytes * 100 overflows int64 above ~92 PiB, wrapping to zero so the
	// volume books nothing and admits against any headroom. Do the multiply in 128
	// bits instead; the quotient cannot overflow because the clamp above makes the
	// divisor at least 100, which is also what keeps bits.Div64 from panicking.
	hi, lo := bits.Mul64(uint64(requestedBytes), 100)
	quotient, _ := bits.Div64(hi, lo, uint64(overcommitPercent))
	return int64(quotient)
}
