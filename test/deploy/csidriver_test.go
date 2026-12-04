// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestCSIDriverDeclaresTheFieldsTheArchitectureFixes pins the CSIDriver block's
// CSIDriver block field by field.
func TestCSIDriverDeclaresTheFieldsTheArchitectureFixes(t *testing.T) {
	driver := object(t, loadBase(t), "CSIDriver/localvolume.k8s.maxf.dev")

	attach, found, err := unstructured.NestedBool(driver, "spec", "attachRequired")
	if err != nil || !found {
		t.Fatalf("spec.attachRequired: found=%v err=%v", found, err)
	}
	if attach {
		t.Errorf("spec.attachRequired = true; we run no external-attacher")
	}

	podInfo, found, err := unstructured.NestedBool(driver, "spec", "podInfoOnMount")
	if err != nil || !found {
		t.Fatalf("spec.podInfoOnMount: found=%v err=%v", found, err)
	}
	if !podInfo {
		t.Errorf("spec.podInfoOnMount = false; the node service needs pod identity")
	}

	capacity, found, err := unstructured.NestedBool(driver, "spec", "storageCapacity")
	if err != nil || !found {
		t.Fatalf("spec.storageCapacity: found=%v err=%v", found, err)
	}
	if !capacity {
		t.Errorf("spec.storageCapacity = false; the scheduler would ignore CSIStorageCapacity")
	}

	fsGroup, found, err := unstructured.NestedString(driver, "spec", "fsGroupPolicy")
	if err != nil || !found {
		t.Fatalf("spec.fsGroupPolicy: found=%v err=%v", found, err)
	}
	if fsGroup != "File" {
		t.Errorf("spec.fsGroupPolicy = %q, want File (inert under VOLUME_MOUNT_GROUP but declared honestly)", fsGroup)
	}

	modes, found, err := unstructured.NestedStringSlice(driver, "spec", "volumeLifecycleModes")
	if err != nil || !found {
		t.Fatalf("spec.volumeLifecycleModes: found=%v err=%v", found, err)
	}
	if len(modes) != 1 || modes[0] != "Persistent" {
		t.Errorf("spec.volumeLifecycleModes = %v, want [Persistent] exactly", modes)
	}
}
