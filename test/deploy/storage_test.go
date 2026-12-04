// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// allEnabledPath is the second generated render, the one with every
// values-gated template turned on.
var allEnabledPath = filepath.Join("testdata", "all-enabled.yaml")

// loadAllEnabled uses the same integer-preserving decoder as loadBase.
func loadAllEnabled(t *testing.T) map[string]map[string]any {
	t.Helper()
	return loadObjects(t, allEnabledPath)
}

// TestStorageClassBindsLateAndAllowsExpansion pins the two fields
// without which this driver's central guarantees do not hold.
func TestStorageClassBindsLateAndAllowsExpansion(t *testing.T) {
	// The name is deliberately reused from the system
	// being replaced, so that migrated PVCs keep resolving.
	class := object(t, loadBase(t), "StorageClass/local-path")

	provisioner, found, err := unstructured.NestedString(class, "provisioner")
	if err != nil || !found {
		t.Fatalf("provisioner: found=%v err=%v", found, err)
	}
	if provisioner != "localvolume.k8s.maxf.dev" {
		t.Errorf("provisioner = %q, want localvolume.k8s.maxf.dev", provisioner)
	}

	mode, found, err := unstructured.NestedString(class, "volumeBindingMode")
	if err != nil || !found {
		t.Fatalf("volumeBindingMode: found=%v err=%v", found, err)
	}
	if mode != "WaitForFirstConsumer" {
		t.Errorf("volumeBindingMode = %q, want WaitForFirstConsumer; the node-pinning "+
			"guarantee depends on it", mode)
	}

	expansion, found, err := unstructured.NestedBool(class, "allowVolumeExpansion")
	if err != nil || !found {
		t.Fatalf("allowVolumeExpansion: found=%v err=%v", found, err)
	}
	if !expansion {
		t.Errorf("allowVolumeExpansion = false; the volume expansion path becomes unreachable")
	}
}

// TestTheDefaultRenderShipsNoPool pins the asymmetry between the two
// values-gated templates.
func TestTheDefaultRenderShipsNoPool(t *testing.T) {
	for key := range loadBase(t) {
		if strings.HasPrefix(key, "LocalVolumePool/") {
			t.Errorf("the default render contains %s; a pool names a real filesystem "+
				"and must be the operator's choice", key)
		}
	}
}

// TestTheStorageClassNamesTheChartsOwnPool pins the 1:1 mapping
// across two objects.
func TestTheStorageClassNamesTheChartsOwnPool(t *testing.T) {
	objects := loadAllEnabled(t)

	class, ok := objects["StorageClass/local-path"]
	if !ok {
		t.Fatalf("no StorageClass/local-path in the all-enabled render")
	}
	named, found, err := unstructured.NestedString(class, "parameters", "pool")
	if err != nil || !found {
		t.Fatalf("StorageClass parameters.pool: found=%v err=%v", found, err)
	}

	if _, ok := objects["LocalVolumePool/"+named]; !ok {
		var pools []string
		for key := range objects {
			if strings.HasPrefix(key, "LocalVolumePool/") {
				pools = append(pools, key)
			}
		}
		t.Errorf("the StorageClass provisions from pool %q, and the chart renders %v; "+
			"every CreateVolume would return PoolNotFound", named, pools)
	}
}

// TestAllEnabledRenderPreservesIntegerFields guards against a decoder
// regression, not a chart defect: utilyaml.NewYAMLToJSONDecoder decodes
// every whole number as float64, so unstructured.NestedInt64 finds
// nothing and fails "0 is of the type float64, expected int64" on a
// field that is present and correctly rendered. loadBase was fixed
// against exactly this bug (see its comment); loadAllEnabled must read
// through the same mechanism, or an integer assertion against the
// all-enabled render fails for a reason that has nothing to do with the
// chart.
func TestAllEnabledRenderPreservesIntegerFields(t *testing.T) {
	pool := object(t, loadAllEnabled(t), "LocalVolumePool/default")

	start, found, err := unstructured.NestedInt64(pool, "spec", "projectIDRange", "start")
	if err != nil || !found {
		t.Fatalf("spec.projectIDRange.start: found=%v err=%v", found, err)
	}
	if start != 100000 {
		t.Errorf("spec.projectIDRange.start = %d, want 100000 (values.yaml)", start)
	}
}

// TestPoolRendersTheOrphanPolicyAndGraceDefaults pins the two
// pool values. Both must render, and both
// must render the CRD's own defaults, for the reason pool.yaml gives
// for legacyGCPolicy: installing a driver must not begin releasing data
// on its own, so the chart says Retain explicitly rather than leaving
// it to a default an operator cannot see in the rendered object.
func TestPoolRendersTheOrphanPolicyAndGraceDefaults(t *testing.T) {
	pool := object(t, loadAllEnabled(t), "LocalVolumePool/default")

	policy, found, err := unstructured.NestedString(pool, "spec", "orphanPolicy")
	if err != nil || !found {
		t.Fatalf("spec.orphanPolicy: found=%v err=%v", found, err)
	}
	if policy != "Retain" {
		t.Errorf("spec.orphanPolicy = %q, want Retain", policy)
	}

	grace, found, err := unstructured.NestedString(pool, "spec", "orphanGracePeriod")
	if err != nil || !found {
		t.Fatalf("spec.orphanGracePeriod: found=%v err=%v (a non-string value is a "+
			"chart bug -- see this test's comment)", found, err)
	}
	if grace != "1h" {
		t.Errorf("spec.orphanGracePeriod = %q, want 1h", grace)
	}
}

// TestPoolRendersTheExhaustionBlockWithTheCRDDefaults pins the values/CRD agreement:
// the chart renders spec.exhaustion always, with values equal to the
// CRD's per-field defaults -- the same six values test/api's
// assertDefaultExhaustion checks on the apiserver side.
func TestPoolRendersTheExhaustionBlockWithTheCRDDefaults(t *testing.T) {
	pool := object(t, loadAllEnabled(t), "LocalVolumePool/default")

	policy, found, err := unstructured.NestedString(pool, "spec", "exhaustion", "outOfSpacePolicy")
	if err != nil || !found || policy != "Disabled" {
		t.Errorf("spec.exhaustion.outOfSpacePolicy = %q found=%v err=%v, want Disabled", policy, found, err)
	}
	for field, want := range map[string]int64{"highWaterPercent": 95, "lowWaterPercent": 85, "minTaintDurationSeconds": 300} {
		got, found, err := unstructured.NestedInt64(pool, "spec", "exhaustion", field)
		if err != nil || !found || got != want {
			t.Errorf("spec.exhaustion.%s = %d found=%v err=%v, want %d (an int, not a string)", field, got, found, err, want)
		}
	}
	for field, want := range map[string][]int64{
		"volumeEventThresholdsPercent": {75, 90, 95, 100},
		"poolEventThresholdsPercent":   {75, 90, 95},
	} {
		raw, found, err := unstructured.NestedSlice(pool, "spec", "exhaustion", field)
		if err != nil || !found {
			t.Fatalf("spec.exhaustion.%s: found=%v err=%v", field, found, err)
		}
		if len(raw) != len(want) {
			t.Fatalf("spec.exhaustion.%s = %v, want %v", field, raw, want)
		}
		for i := range want {
			if got, ok := raw[i].(int64); !ok || got != want[i] {
				t.Errorf("spec.exhaustion.%s[%d] = %v (%T), want %d", field, i, raw[i], raw[i], want[i])
			}
		}
	}
}
