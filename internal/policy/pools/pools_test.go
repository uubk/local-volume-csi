// SPDX-License-Identifier: Apache-2.0

package pools_test

import (
	"os"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

func TestKeyForDefaultsWhenUnset(t *testing.T) {
	var pool v1alpha1.LocalVolumePool
	if got := pools.KeyFor(&pool); got != pools.DefaultNodeIdentityKey {
		t.Fatalf("KeyFor(empty) = %q, want %q", got, pools.DefaultNodeIdentityKey)
	}
}

func TestKeyForHonoursAnExplicitKey(t *testing.T) {
	pool := v1alpha1.LocalVolumePool{}
	pool.Spec.NodeIdentityKey = "topology.example.com/rack"
	if got := pools.KeyFor(&pool); got != "topology.example.com/rack" {
		t.Fatalf("KeyFor = %q, want the pool's own key", got)
	}
}

// TestDefaultMatchesTheCRDDefault is the drift guard that actually
// matters. The constant and the +kubebuilder:default marker on
// LocalVolumePoolSpec.NodeIdentityKey are two independent statements of
// one value: the apiserver defaults stored objects from the marker,
// while KeyFor defaults in-memory ones from the constant.
func TestDefaultMatchesTheCRDDefault(t *testing.T) {
	const crd = "../../../config/crd/bases/localvolume.k8s.maxf.dev_localvolumepools.yaml"

	raw, err := os.ReadFile(crd)
	if err != nil {
		t.Fatalf("reading %s: %v", crd, err)
	}

	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									NodeIdentityKey struct {
										Default string `json:"default"`
									} `json:"nodeIdentityKey"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parsing %s: %v", crd, err)
	}

	if len(doc.Spec.Versions) == 0 {
		t.Fatalf("%s: spec.versions is empty", crd)
	}

	got := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.NodeIdentityKey.Default
	if got != pools.DefaultNodeIdentityKey {
		t.Fatalf("CRD default for spec.nodeIdentityKey = %q, want pools.DefaultNodeIdentityKey %q; "+
			"a pool created before this divergence resolves differently from one created after",
			got, pools.DefaultNodeIdentityKey)
	}
}

func testPool(name string, selector map[string]string, identityKey string) v1alpha1.LocalVolumePool {
	return v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            "/opt/" + name,
			NodeSelector:    selector,
			NodeIdentityKey: identityKey,
		},
	}
}

func poolNames(all []v1alpha1.LocalVolumePool) []string {
	names := make([]string, len(all))
	for i, p := range all {
		names[i] = p.Name
	}
	return names
}

// An empty selector selects every node.
func TestSelectEmptySelectorMatchesAll(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{testPool("default", nil, "")}

	got := pools.Select(all, map[string]string{"kubernetes.io/hostname": "worker-07"})
	if len(got) != 1 {
		t.Fatalf("selected %v, want [default]", poolNames(got))
	}
}

func TestSelectMatchesLabels(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{
		testPool("ssd", map[string]string{"disk": "ssd"}, ""),
		testPool("hdd", map[string]string{"disk": "hdd"}, ""),
	}

	got := pools.Select(all, map[string]string{"disk": "ssd"})
	if len(got) != 1 || got[0].Name != "ssd" {
		t.Fatalf("selected %v, want [ssd]", poolNames(got))
	}
}

// Every term must match, not merely one of them.
func TestSelectRequiresAllTerms(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{
		testPool("fast-ssd", map[string]string{"disk": "ssd", "tier": "fast"}, ""),
	}

	got := pools.Select(all, map[string]string{"disk": "ssd"})
	if len(got) != 0 {
		t.Fatalf("selected %v with only one of two terms matching, want none", poolNames(got))
	}
}

// Selection order must be deterministic, or the status object churns
// between equivalent orderings and diffs become unreadable.
func TestSelectIsSortedByName(t *testing.T) {
	all := []v1alpha1.LocalVolumePool{
		testPool("zebra", nil, ""),
		testPool("alpha", nil, ""),
		testPool("mike", nil, ""),
	}

	got := poolNames(pools.Select(all, nil))
	want := []string{"alpha", "mike", "zebra"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// spec.path reaches os.Chmod(0777) and os.RemoveAll as root, and the CRD
// constrains it only with startsWith('/') — so this function is the only
// thing standing between a hand-written LocalVolume and an arbitrary
// directory on the node.
func TestPathWithin(t *testing.T) {
	cases := []struct {
		name     string
		poolPath string
		path     string
		want     bool
	}{
		{"a child of the pool root", "/opt/pool", "/opt/pool/pvc-1", true},
		{"a grandchild of the pool root", "/opt/pool", "/opt/pool/nested/pvc-1", true},
		{"a trailing separator on the pool root", "/opt/pool/", "/opt/pool/pvc-1", true},
		{"doubled separators", "/opt//pool", "/opt/pool//pvc-1", true},
		{"the pool root itself", "/opt/pool", "/opt/pool", false},
		{"the pool root with a trailing separator", "/opt/pool", "/opt/pool/", false},
		{"a sibling sharing the pool root as a string prefix", "/opt/pool", "/opt/pool-evil", false},
		{"a sibling reached back through the pool root", "/opt/pool", "/opt/pool/../pool-evil", false},
		{"an escape to kubelet's directory", "/opt/pool", "/opt/pool/../../var/lib/kubelet", false},
		{"an unrelated absolute path", "/opt/pool", "/var/lib/kubelet", false},
		{"a relative path", "/opt/pool", "opt/pool/pvc-1", false},
		{"a pool rooted at the filesystem root", "/", "/var/lib/kubelet", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pools.PathWithin(tc.poolPath, tc.path); got != tc.want {
				t.Fatalf("PathWithin(%q, %q) = %v, want %v",
					tc.poolPath, tc.path, got, tc.want)
			}
		})
	}
}

func TestAllocatable(t *testing.T) {
	cases := []struct {
		name                                  string
		limit, reserved, allocated, available int64
		want                                  int64
	}{
		{"the budget binds", 100, 10, 30, 500, 60},
		{"the filesystem binds", 100, 10, 30, 40, 40},
		{"an overbooked pool has nothing, not less", 100, 10, 200, 500, 0},
		{"an uninspected pool publishes zeros", 0, 0, 30, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pools.Allocatable(tc.limit, tc.reserved, tc.allocated, tc.available); got != tc.want {
				t.Fatalf("Allocatable = %d, want %d", got, tc.want)
			}
		})
	}
}
