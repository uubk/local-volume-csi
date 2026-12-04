// SPDX-License-Identifier: Apache-2.0

package enforcement

import "testing"

func TestPolicyForReadsTheLabel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		want    Policy
		wantErr bool
		// catches names the wrong implementation this row rejects.
		catches string
	}{
		{
			name: "absent means Reject", labels: nil, want: PolicyReject,
			catches: "a nil-map dereference, and any implementation that treats " +
				"an absent label as permissive",
		},
		{
			name: "empty value means Reject", labels: map[string]string{Label: ""},
			want:    PolicyReject,
			catches: "an implementation that only checks presence, not value",
		},
		{
			name: "explicit Reject is accepted as a no-op", labels: map[string]string{Label: "Reject"},
			want: PolicyReject,
			catches: "an implementation that rejects the explicit spelling, which " +
				"is required so a bulk script can be uniform",
		},
		{
			name: "GrowToActual", labels: map[string]string{Label: "GrowToActual"},
			want: PolicyGrowToActual, catches: "a missing case",
		},
		{
			name: "Force", labels: map[string]string{Label: "Force"},
			want: PolicyForce, catches: "a missing case",
		},
		{
			name:    "unrecognised value is an ERROR, not a silent Reject",
			labels:  map[string]string{Label: "growtoactual"},
			wantErr: true,
			catches: "the exact failure the typed label prevents: an " +
				"untyped label whose typo silently means Reject. Lower-case is " +
				"the likeliest typo and must NOT be accepted",
		},
		{
			name:    "an unrelated label is ignored",
			labels:  map[string]string{"example.com/enforcement": "Force"},
			want:    PolicyReject,
			catches: "a suffix or contains match on the key instead of an exact one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PolicyFor(tc.labels)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error (catches: %s), got policy %q", tc.catches, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q (catches: %s)", got, tc.want, tc.catches)
			}
		})
	}
}

func TestForcedIsFalseUnlessExplicit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		want    bool
		catches string
	}{
		{
			name: "absent", labels: nil, want: false,
			catches: "a nil-map dereference",
		},
		{
			name: "empty value", labels: map[string]string{Label: ""}, want: false,
			catches: "an implementation that only checks presence, not value",
		},
		{
			name: "explicit Reject", labels: map[string]string{Label: "Reject"}, want: false,
			catches: "an implementation that treats any recognised value as forced",
		},
		{
			name: "GrowToActual", labels: map[string]string{Label: "GrowToActual"}, want: false,
			catches: "an implementation that conflates GrowToActual with Force, which " +
				"is the one data-affecting value",
		},
		{
			name: "Force", labels: map[string]string{Label: "Force"}, want: true,
			catches: "a missing case, which would leave the node agent never honouring " +
				"an explicit Force",
		},
		{
			name:   "unrecognised value must swallow the error toward false, not true",
			labels: map[string]string{Label: "force"}, want: false,
			catches: "an implementation that lets PolicyFor's error propagate Forced " +
				"toward true -- the UNSAFE direction. Forced's own doc comment requires " +
				"reading an unparseable label as NOT forced; only PolicyFor is allowed " +
				"to surface the error",
		},
		{
			name:    "an unrelated label is ignored",
			labels:  map[string]string{"example.com/enforcement": "Force"},
			want:    false,
			catches: "a suffix or contains match on the key instead of an exact one",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Forced(tc.labels); got != tc.want {
				t.Errorf("Forced(%v) = %v, want %v (catches: %s)", tc.labels, got, tc.want, tc.catches)
			}
		})
	}
}
