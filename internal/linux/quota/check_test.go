// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckQuota(t *testing.T) {
	tests := []struct {
		name       string
		st         Status
		wantErr    error
		wantReason string
	}{
		{"both on", Status{AccountingEnabled: true, EnforcementEnabled: true}, nil, ""},
		{"accounting off wins over enforcement off", Status{}, ErrQuotaAccountingDisabled, ReasonQuotaAccountingDisabled},
		{"enforcement off", Status{AccountingEnabled: true}, ErrQuotaEnforcementDisabled, ReasonQuotaEnforcementDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckQuota("/srv/pool", &tt.st)
			if !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) {
				t.Fatalf("CheckQuota = %v, want %v", err, tt.wantErr)
			}
			if err == nil {
				return
			}
			var ue *UnsupportedError
			if !errors.As(err, &ue) || ue.Reason != tt.wantReason {
				t.Fatalf("reason = %+v, want %s", ue, tt.wantReason)
			}
			if tt.wantReason == ReasonQuotaEnforcementDisabled && !strings.Contains(ue.Remedy, "/srv/pool") {
				t.Errorf("remedy %q does not name the path it was given", ue.Remedy)
			}
		})
	}
}
