// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"testing"

	"github.com/uubk/local-volume-csi/internal/policy/legacygc/legacygctest"
)

// TestFixtureConstantsMatchTheEvaluator pins legacygctest's restated
// AnnotationProvisionedBy and ProvisionerLocalPath against this package's own,
// mirroring internal/policy/reaper/constants_test.go. legacygctest cannot import
// this package (see its own comment on the restatement for the cycle), so this
// is the only direction the pin can run. A drift here is silent in production:
// the fixtures would stop matching a real local-path-provisioner PV and every
// test built on them would pass for the wrong reason.
func TestFixtureConstantsMatchTheEvaluator(t *testing.T) {
	if legacygctest.AnnotationProvisionedBy != AnnotationProvisionedBy {
		t.Errorf("legacygctest.AnnotationProvisionedBy = %q, legacygc.AnnotationProvisionedBy = %q",
			legacygctest.AnnotationProvisionedBy, AnnotationProvisionedBy)
	}
	if legacygctest.ProvisionerLocalPath != ProvisionerLocalPath {
		t.Errorf("legacygctest.ProvisionerLocalPath = %q, legacygc.ProvisionerLocalPath = %q",
			legacygctest.ProvisionerLocalPath, ProvisionerLocalPath)
	}
}
