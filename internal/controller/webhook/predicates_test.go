// SPDX-License-Identifier: Apache-2.0

package webhook

import "testing"

// Overlap is decided from the label maps alone, never by
// listing Nodes. Two equality selectors can select a common node exactly
// when they agree on every key they share -- a node carrying the union of
// both maps satisfies both.
func TestSelectorsOverlap(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b map[string]string
		want bool
	}{
		{"both empty select every node", nil, nil, true},
		{"empty overlaps anything", nil, map[string]string{"disk": "nvme"}, true},
		{"anything overlaps empty", map[string]string{"disk": "nvme"}, nil, true},
		{"same key same value", map[string]string{"disk": "nvme"}, map[string]string{"disk": "nvme"}, true},
		{"same key different value is disjoint", map[string]string{"disk": "nvme"}, map[string]string{"disk": "hdd"}, false},
		{"disjoint KEYS still overlap: a node may carry both labels",
			map[string]string{"disk": "nvme"}, map[string]string{"rack": "r1"}, true},
		{"agreeing on the shared key overlaps despite extra keys",
			map[string]string{"disk": "nvme", "rack": "r1"}, map[string]string{"disk": "nvme", "zone": "z1"}, true},
		{"one disagreeing key is enough to separate them",
			map[string]string{"disk": "nvme", "rack": "r1"}, map[string]string{"disk": "hdd", "rack": "r1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectorsOverlap(tc.a, tc.b); got != tc.want {
				t.Errorf("selectorsOverlap(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			// The relation is symmetric by definition. Asserting it here
			// rather than trusting the implementation means a version
			// that only scans one map's keys cannot pass: with a
			// disagreeing key present in both maps it would be caught
			// either way, but "extra keys in a only" is the asymmetric
			// case, and the row above supplies it.
			if got := selectorsOverlap(tc.b, tc.a); got != tc.want {
				t.Errorf("selectorsOverlap(%v, %v) = %v, want %v (asymmetric!)", tc.b, tc.a, got, tc.want)
			}
		})
	}
}

// Equality is the degenerate case of nesting and is refused
// with it. The separator boundary is what keeps /data and /database
// apart -- a bare strings.HasPrefix would collide them, which is the
// classic form of this bug.
func TestPathsNest(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"identical paths are the degenerate nesting", "/data", "/data", true},
		{"identical after cleaning", "/data", "/data/", true},
		{"b inside a", "/data", "/data/fast", true},
		{"a inside b", "/data/fast", "/data", true},
		{"deeply nested", "/data", "/data/a/b/c", true},
		{"shared prefix but NOT a path boundary", "/data", "/database", false},
		{"shared prefix the other way", "/database", "/data", false},
		{"siblings", "/data/fast", "/data/slow", false},
		{"unrelated", "/data", "/opt/local-volume", false},
		{"cleaning collapses traversal", "/data/fast/..", "/data", true},
		{"a pool rooted at / contains every other pool", "/", "/data", true},
		{"root against itself is the degenerate case", "/", "/", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pathsNest(tc.a, tc.b); got != tc.want {
				t.Errorf("pathsNest(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if got := pathsNest(tc.b, tc.a); got != tc.want {
				t.Errorf("pathsNest(%q, %q) = %v, want %v (asymmetric!)", tc.b, tc.a, got, tc.want)
			}
		})
	}
}
