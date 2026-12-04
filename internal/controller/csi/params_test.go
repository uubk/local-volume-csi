// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// assertParamsEqual compares the fields of Params that parseParams is
// responsible for, one at a time, so a failing test names the field that
// differs instead of dumping two structs and leaving the reader to diff
// them. Claim is compared by nil-ness first and then by Namespace/Name,
// since a nil-vs-populated mismatch and a populated-but-wrong mismatch are
// different bugs and deserve different messages.
func assertParamsEqual(t *testing.T, got, want Params, catches string) {
	t.Helper()

	if got.PoolName != want.PoolName {
		t.Errorf("PoolName = %q, want %q\ncatches: %s", got.PoolName, want.PoolName, catches)
	}
	if got.OvercommitPercent != want.OvercommitPercent {
		t.Errorf("OvercommitPercent = %d, want %d\ncatches: %s", got.OvercommitPercent, want.OvercommitPercent, catches)
	}
	if got.InodeLimitPerGiB != want.InodeLimitPerGiB {
		t.Errorf("InodeLimitPerGiB = %d, want %d\ncatches: %s", got.InodeLimitPerGiB, want.InodeLimitPerGiB, catches)
	}

	switch {
	case (got.Claim == nil) != (want.Claim == nil):
		t.Errorf("Claim = %v, want %v\ncatches: %s", got.Claim, want.Claim, catches)
	case got.Claim != nil && want.Claim != nil:
		if got.Claim.Namespace != want.Claim.Namespace || got.Claim.Name != want.Claim.Name {
			t.Errorf("Claim = %+v, want %+v\ncatches: %s", got.Claim, want.Claim, catches)
		}
	}
}

func TestParseParams(t *testing.T) {
	cases := []struct {
		name    string
		params  map[string]string
		want    Params
		wantErr bool
		catches string
	}{
		{
			name:   "the pool alone is enough",
			params: map[string]string{"pool": "fast"},
			want:   Params{PoolName: "fast"},
		},
		{
			name: "every knob at once",
			params: map[string]string{
				"pool":                             "fast",
				"overcommitPercent":                "400",
				"inodeLimitPerGiB":                 "65536",
				"csi.storage.k8s.io/pvc/name":      "data-postgres-0",
				"csi.storage.k8s.io/pvc/namespace": "prod",
				"csi.storage.k8s.io/pv/name":       "pvc-3f2c1b9e",
			},
			want: Params{
				PoolName:          "fast",
				OvercommitPercent: 400,
				InodeLimitPerGiB:  65536,
				Claim:             &v1alpha1.ClaimRef{Namespace: "prod", Name: "data-postgres-0"},
			},
			catches: "an implementation that parses overcommitPercent into InodeLimitPerGiB or vice versa; 400 and 65536 differ, so a swap is observable",
		},
		{
			name:    "a missing pool is rejected",
			params:  map[string]string{},
			wantErr: true,
			catches: "an implementation that defaults the pool to \"default\". The mapping is 1:1 and explicit; guessing it would provision into a pool the admin never named",
		},
		{
			name:    "an empty pool value is rejected",
			params:  map[string]string{"pool": ""},
			wantErr: true,
			catches: "a bare map lookup with no emptiness check, which turns a typo'd StorageClass into a PoolNotFound on every volume",
		},
		{
			name:    "an unparseable overcommitPercent is rejected",
			params:  map[string]string{"pool": "fast", "overcommitPercent": "lots"},
			wantErr: true,
			catches: "an implementation that swallows the strconv error and leaves 0, which would then be resolved to the default 100 -- the exact silent misconfiguration this check exists to eliminate",
		},
		{
			name:    "an overcommitPercent below 100 is rejected",
			params:  map[string]string{"pool": "fast", "overcommitPercent": "50"},
			wantErr: true,
			catches: "an implementation that accepts any integer. Below 100 books MORE than the volume can ever use, and the CRD's Minimum=100 would reject the object anyway -- at which point the error surfaces as an opaque admission failure instead of a named parameter",
		},
		{
			name:   "an overcommitPercent of exactly 100 is accepted",
			params: map[string]string{"pool": "fast", "overcommitPercent": "100"},
			want:   Params{PoolName: "fast", OvercommitPercent: 100},
			catches: "a < vs <= slip in the bounds check. 100 is the boundary itself, and the " +
				"value an admin is most likely to write explicitly (\"no overcommit\") -- the " +
				"400 and 50 rows on either side of it cannot catch an off-by-one at the boundary",
		},
		{
			name:    "an unparseable inodeLimitPerGiB is rejected",
			params:  map[string]string{"pool": "fast", "inodeLimitPerGiB": "lots"},
			wantErr: true,
			catches: "the same swallow-the-error shape as the row above, on the other field. This row is what covers the strconv branch: \"-1\" below parses SUCCESSFULLY and therefore exercises only the range check",
		},
		{
			name:    "a negative inodeLimitPerGiB is rejected",
			params:  map[string]string{"pool": "fast", "inodeLimitPerGiB": "-1"},
			wantErr: true,
			catches: "an implementation with no range check. It does NOT catch a swallowed parse error -- \"-1\" parses fine -- which is why the row above exists",
		},
		{
			name:    "an unknown parameter is rejected",
			params:  map[string]string{"pool": "fast", "inodeLimitPerGib": "65536"},
			wantErr: true,
			catches: "an implementation that ignores unknown keys. Note the typo is a LOWERCASE b -- an admin who writes this and sees no error concludes the setting took effect",
		},
		{
			name: "CO-supplied csi.storage.k8s.io keys are never unknown",
			params: map[string]string{
				"pool": "fast",
				"csi.storage.k8s.io/controller-expand-secret-name": "whatever",
			},
			want:    Params{PoolName: "fast"},
			catches: "an allow-list that enumerates only the three extra-create-metadata keys; the CO owns that whole prefix and adds to it between releases",
		},
		{
			name:    "a PVC name with no namespace yields no claim",
			params:  map[string]string{"pool": "fast", "csi.storage.k8s.io/pvc/name": "data-postgres-0"},
			want:    Params{PoolName: "fast"},
			catches: "an implementation that builds a half-populated ClaimRef. A claim with no namespace is not a claim, and the CRD rejects it -- turning a missing --extra-create-metadata flag into a failed provision rather than a null claim",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseParams(tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseParams(%v) = %+v, want an error\ncatches: %s", tc.params, got, tc.catches)
				}
				if code := status.Code(err); code != codes.InvalidArgument {
					t.Fatalf("error code = %v, want InvalidArgument", code)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseParams(%v): %v\ncatches: %s", tc.params, err, tc.catches)
			}
			assertParamsEqual(t, *got, tc.want, tc.catches)
		})
	}
}
