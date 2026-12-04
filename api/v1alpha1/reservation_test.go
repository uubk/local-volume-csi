// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import "testing"

func TestReservationFor(t *testing.T) {
	cases := []struct {
		name      string
		requested int64
		percent   int32
		want      int64
		catches   string
	}{
		{
			name: "no overcommit books the full request", requested: 80 << 30,
			percent: 100, want: 80 << 30,
			catches: "the worked example: an 80Gi database volume at 100 books the full 80Gi",
		},
		{
			name: "overcommit divides the reservation", requested: 8 << 30,
			percent: 400, want: 2 << 30,
			catches: "the other worked example: an 8Gi scratch volume at 400 books 2Gi. " +
				"An implementation that returned requestedBytes -- conflating the reservation " +
				"with bhard, which is a bug -- gives 8Gi here",
		},
		{
			name: "a zero percent is treated as 100", requested: 1 << 30,
			percent: 0, want: 1 << 30,
			catches: "this runs against objects that never went through admission, so the CRD's " +
				"Minimum=100 cannot be trusted. Dividing by a literal zero panics; " +
				"treating zero as zero-overcommit would book nothing at all",
		},
		{
			name: "a negative percent is treated as 100", requested: 1 << 30,
			percent: -5, want: 1 << 30,
			catches: "a guard written as `if overcommitPercent == 0` rather than `<= 0` passes " +
				"the row above and produces a NEGATIVE reservation here, which admits " +
				"against any headroom",
		},
		{
			// hi = (1<<62 * 100) >> 64 = 25, and bits.Div64 panics whenever the
			// divisor is <= hi, so a guard clamping only non-positive percents panics.
			name:      "a percent below 100 is clamped, not just a non-positive one -- panic case",
			requested: 1 << 62, percent: 1, want: 1 << 62,
			catches: "a guard written as `if overcommitPercent <= 0` leaves 1 unclamped, since " +
				"1 is positive. bits.Div64 panics whenever its divisor is <= hi; here " +
				"hi is 25 and the divisor 1 is <= 25, so the naive guard crashes the " +
				"whole process instead of returning a value",
		},
		{
			// Same lenient guard, but 26 > hi=25 so bits.Div64 returns rather than
			// panics — past math.MaxInt64, wrapping negative on conversion.
			name:      "a percent below 100 is clamped, not just a non-positive one -- wrap case",
			requested: 1 << 62, percent: 26, want: 1 << 62,
			catches: "the same lenient guard leaves 26 unclamped too. This time bits.Div64 " +
				"does not panic, but the quotient 17737253917028415015 is past " +
				"math.MaxInt64, so int64(quotient) wraps to a NEGATIVE reservation. A " +
				"negative result here means the quotient overflowed int64 and wrapped, " +
				"which would clear an allocatable-vs-reservation admission check " +
				"unconditionally -- silent over-admission, and worse than the panic above " +
				"because nothing reports it",
		},
		{
			name: "rounds down rather than up", requested: 10, percent: 300, want: 3,
			catches: "integer division truncates; an implementation reaching for math.Ceil " +
				"or adding percent-1 before dividing books 4 and over-reserves every volume",
		},
		{
			// 1<<62 * 100 == 25 * 2^64, so a naive int64 multiply wraps to exactly
			// zero and the volume books nothing.
			name:      "does not overflow past the int64 multiply boundary",
			requested: 1 << 62, percent: 100, want: 1 << 62,
			catches: "`requestedBytes * 100 / percent` overflows int64 above ~92 PiB. At exactly " +
				"1<<62 the product is 25*2^64, so it wraps to zero and the volume books " +
				"NOTHING. The result itself always fits, because percent >= 100 makes the " +
				"quotient at most requestedBytes",
		},
		{
			name:      "does not overflow when overcommit also applies",
			requested: 1 << 62, percent: 400, want: 1 << 60,
			catches: "the same overflow with a divisor that actually divides, so a fix that " +
				"special-cased percent == 100 rather than widening the multiply is caught",
		},
		{
			name: "a zero request books nothing", requested: 0, percent: 100, want: 0,
			catches: "the uint64 conversion in the widened multiply must not be reached with a " +
				"non-positive input, where it would produce a vast positive number",
		},
		{
			// percent is 400, not 100: at 100 the multiply and divide share a divisor
			// and uint64(-5)*100/100 round-trips back to -5, hiding the failure.
			name: "a negative request books nothing", requested: -5, percent: 400, want: 0,
			catches: "the row above only exercises requestedBytes == 0. A guard narrowed to " +
				"`requestedBytes == 0` passes that row unchanged but lets a negative " +
				"requestedBytes reach the widened multiply, where uint64(-5) becomes " +
				"18446744073709551611 and resolves to 4611686018427387902 -- a vast " +
				"positive reservation instead of the intended zero",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReservationFor(tc.requested, tc.percent); got != tc.want {
				t.Fatalf("ReservationFor(%d, %d) = %d, want %d\ncatches: %s",
					tc.requested, tc.percent, got, tc.want, tc.catches)
			}
		})
	}
}
