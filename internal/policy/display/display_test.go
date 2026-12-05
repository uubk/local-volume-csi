// SPDX-License-Identifier: Apache-2.0

package display

import "testing"

func TestBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 1023: "1023", 1 << 10: "1Ki", 3 << 20: "3Mi", 250 << 20: "250Mi", 7700 << 20: "7.5Gi", 400 << 30: "400Gi", 2 << 40: "2Ti"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestBytesOf(t *testing.T) {
	for _, tc := range []struct {
		used, total int64
		want        string
	}{
		{77746176, 2 << 30, "74.1Mi (3%)"},
		{4096, 64 << 20, "4Ki (0%)"},
		// Rounded down: 99.9% must not read as full.
		{(1 << 30) - 1<<20, 1 << 30, "1023Mi (99%)"},
		{1 << 30, 1 << 30, "1Gi (100%)"},
		// Account mode can hold more than was requested.
		{3 << 30, 2 << 30, "3Gi (150%)"},
		{5 << 20, 0, "5Mi"},
	} {
		if got := BytesOf(tc.used, tc.total); got != tc.want {
			t.Errorf("BytesOf(%d, %d) = %q, want %q", tc.used, tc.total, got, tc.want)
		}
	}
}

func TestCountOf(t *testing.T) {
	if got, want := CountOf(320050, 31457280), "320050 (1%)"; got != want {
		t.Errorf("CountOf = %q, want %q", got, want)
	}
	if got, want := CountOf(32, 0), "32"; got != want {
		t.Errorf("CountOf with no limit = %q, want %q", got, want)
	}
}
