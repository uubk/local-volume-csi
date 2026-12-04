// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"reflect"
	"sort"
	"testing"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/node/volumefs"
)

// volumefs duplicates the Releasing phase string to stay free of
// Kubernetes types. Nothing links the two at compile time, so this is the
// link.
func TestPhaseReleasingMatchesTheAPIConstant(t *testing.T) {
	if volumefs.PhaseReleasing != string(v1alpha1.VolumePhaseReleasing) {
		t.Fatalf("volumefs.PhaseReleasing = %q, v1alpha1.VolumePhaseReleasing = %q; "+
			"the descriptor's phase must be the CRD's spelling; recovery reads it",
			volumefs.PhaseReleasing, v1alpha1.VolumePhaseReleasing)
	}
}

// A field added to one ProjectIDRange and not the other would compile
// fine and be silently dropped by the conversion below. Comparing field
// count alone would let a rename through, so names and types are both
// compared, in order.
func TestProjectIDRangeShapesMatch(t *testing.T) {
	apiType := reflect.TypeOf(v1alpha1.ProjectIDRange{})
	fsType := reflect.TypeOf(volumefs.ProjectIDRange{})

	if apiType.NumField() != fsType.NumField() {
		t.Fatalf("v1alpha1.ProjectIDRange has %d fields, volumefs.ProjectIDRange has %d; "+
			"projectIDRange() would silently drop the difference",
			apiType.NumField(), fsType.NumField())
	}
	for i := 0; i < apiType.NumField(); i++ {
		a, f := apiType.Field(i), fsType.Field(i)
		if a.Name != f.Name || a.Type != f.Type {
			t.Fatalf("field %d: v1alpha1 has %s %s, volumefs has %s %s",
				i, a.Name, a.Type, f.Name, f.Type)
		}
	}
}

// Start and End are deliberately different values. With Start == End a
// conversion that swapped them would pass.
func TestProjectIDRangeConversionKeepsBoundsInPlace(t *testing.T) {
	got := projectIDRange(v1alpha1.ProjectIDRange{Start: 1000, End: 2000})
	if got.Start != 1000 || got.End != 2000 {
		t.Fatalf("projectIDRange = %+v, want {Start:1000 End:2000}", got)
	}
}

// The two pools carry distinct ranges. With identical ranges an
// implementation returning only the first pool's would pass.
func TestManagedRangesCoversEveryPool(t *testing.T) {
	pools := []v1alpha1.LocalVolumePool{
		{Spec: v1alpha1.LocalVolumePoolSpec{ProjectIDRange: v1alpha1.ProjectIDRange{Start: 1000, End: 1999}}},
		{Spec: v1alpha1.LocalVolumePoolSpec{ProjectIDRange: v1alpha1.ProjectIDRange{Start: 5000, End: 5999}}},
	}

	got := managedRanges(pools)
	want := []volumefs.ProjectIDRange{{Start: 1000, End: 1999}, {Start: 5000, End: 5999}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("managedRanges = %+v, want %+v", got, want)
	}
}

// The Claim conversion is deliberately lossy: v1alpha1.ClaimRef carries a
// UID and volumefs.Claim does not, because the descriptor
// example is namespace and name only. A structural equality guard like
// TestProjectIDRangeShapesMatch would therefore fail on a field that is
// correctly dropped.
func TestClaimShapesMatchExceptForTheDroppedUID(t *testing.T) {
	apiType := reflect.TypeOf(v1alpha1.ClaimRef{})
	fsType := reflect.TypeOf(volumefs.Claim{})

	apiFields := map[string]reflect.Type{}
	for i := 0; i < apiType.NumField(); i++ {
		f := apiType.Field(i)
		apiFields[f.Name] = f.Type
	}

	carried := map[string]bool{}
	for i := 0; i < fsType.NumField(); i++ {
		f := fsType.Field(i)
		apiFieldType, ok := apiFields[f.Name]
		if !ok {
			t.Fatalf("volumefs.Claim has field %s, which v1alpha1.ClaimRef does not; "+
				"descriptorClaim cannot populate it", f.Name)
		}
		if apiFieldType != f.Type {
			t.Fatalf("field %s: v1alpha1.ClaimRef has %s, volumefs.Claim has %s",
				f.Name, apiFieldType, f.Type)
		}
		carried[f.Name] = true
	}

	var dropped []string
	for name := range apiFields {
		if !carried[name] {
			dropped = append(dropped, name)
		}
	}
	sort.Strings(dropped)
	if !reflect.DeepEqual(dropped, []string{"UID"}) {
		t.Fatalf("v1alpha1.ClaimRef fields not carried into the descriptor = %v, want exactly [UID]; "+
			"a new field here is a decision about whether the descriptor should record it",
			dropped)
	}
}

// Namespace and Name are deliberately different values. With them equal a
// conversion that swapped them would pass.
func TestDescriptorClaimCarriesNamespaceAndName(t *testing.T) {
	volume := &v1alpha1.LocalVolume{
		Spec: v1alpha1.LocalVolumeSpec{
			Claim: &v1alpha1.ClaimRef{Namespace: "prod", Name: "data-postgres-0", UID: "u-1"},
		},
	}

	got := descriptorClaim(volume)
	if got == nil {
		t.Fatal("descriptorClaim returned nil for a volume that carries a claim")
	}
	if got.Namespace != "prod" || got.Name != "data-postgres-0" {
		t.Fatalf("descriptorClaim = %+v, want {Namespace:prod Name:data-postgres-0}", got)
	}
}

// A null claim is honest about what the writer knew, which is more useful
// in a forensic context than a guess — and the descriptor's `claim` key
// has no omitempty precisely so that null is distinguishable from "an
// older writer had no such field".
func TestDescriptorClaimIsNilWhenTheVolumeHasNone(t *testing.T) {
	if got := descriptorClaim(&v1alpha1.LocalVolume{}); got != nil {
		t.Fatalf("descriptorClaim = %+v for a volume with no claim, want nil", got)
	}
}
