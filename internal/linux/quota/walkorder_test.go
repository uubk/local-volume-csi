// SPDX-License-Identifier: Apache-2.0

package quota_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

// TestCompareWalkOrder pins the ONE property the resume cursor depends
// on: that CompareWalkOrder agrees with filepath.WalkDir's actual
// traversal order. Step 3 checks that agreement against a real walk; this
// table pins the specific pairs a plausible wrong implementation gets
// wrong.
func TestCompareWalkOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		a, b    string
		want    int
		catches string
	}{
		{
			name: "the root precedes everything", a: ".", b: "sub", want: -1,
			catches: "an implementation that emits the root last, or one that never " +
				"returns -1. It does NOT catch an implementation that treats \".\" " +
				"as an ordinary name: '.' is 0x2E and 's' is 0x73, so a plain lexical " +
				"compare passes this row -- row 2 is the one that catches that. This " +
				"row is still not redundant with row 2: a REVERSED plain-string " +
				"comparator, strings.Compare(b, a), passes row 2 by accident because " +
				"\"!archive\" < \".\", and is caught here and nowhere else in the " +
				"pair.",
		},
		{
			name: "the root precedes a name sorting below a dot",
			a:    ".", b: "!archive", want: -1,
			catches: "the SPECIFIC bug of comparing \".\" lexically. '!' is 0x21 " +
				"and '.' is 0x2E, so a lexical compare puts !archive FIRST -- but " +
				"WalkDir always emits the root first. Without the explicit root " +
				"case, a resumed walk would skip the entire tree.",
		},
		{
			name: "a directory precedes its own children", a: "sub", b: "sub/f1", want: -1,
			catches: "an implementation with no ancestor rule; WalkDir is pre-order",
		},
		{
			name: "a deeper path under an earlier sibling precedes a later sibling",
			a:    "a/b", b: "a.txt", want: -1,
			catches: "NAIVE STRING COMPARISON, which is the whole reason this " +
				"function exists. '.' is 0x2E and '/' is 0x2F, so \"a.txt\" < \"a/b\" " +
				"as strings -- but ReadDir sorts \"a\" before \"a.txt\", descends " +
				"into it, and emits a/b first.",
		},
		{
			name: "siblings sort by name", a: "sub/f1", b: "sub/f2", want: -1,
			catches: "an implementation comparing only depth",
		},
		{
			name: "equal paths compare equal", a: "sub/f1", b: "sub/f1", want: 0,
			catches: "an implementation that never returns 0, which would make a " +
				"resumed walk re-stamp its own cursor entry forever",
		},
		{
			name: "the comparison is antisymmetric", a: "sub/f2", b: "sub/f1", want: 1,
			catches: "an implementation that only ever returns -1 or 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := quota.CompareWalkOrder(tc.a, tc.b); got != tc.want {
				t.Fatalf("CompareWalkOrder(%q, %q) = %d, want %d (catches: %s)",
					tc.a, tc.b, got, tc.want, tc.catches)
			}
		})
	}
}

// TestCompareWalkOrderAgreesWithWalkDir builds a fixture on a temp
// filesystem, records the order filepath.WalkDir ACTUALLY emits, and
// asserts CompareWalkOrder reproduces exactly that order.
func TestCompareWalkOrderAgreesWithWalkDir(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "a/deep", "sub", "!archive"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"a.txt", "a/b", "a/deep/z", "sub/f1", "sub/f2", "!archive/x"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var actual []string
	if err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		actual = append(actual, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sorted := append([]string(nil), actual...)
	sort.Slice(sorted, func(i, j int) bool {
		return quota.CompareWalkOrder(sorted[i], sorted[j]) < 0
	})

	if !reflect.DeepEqual(actual, sorted) {
		t.Fatalf("CompareWalkOrder disagrees with filepath.WalkDir\n WalkDir: %v\n  sorted: %v",
			actual, sorted)
	}
	t.Logf("walk order verified over %d entries: %v", len(actual), actual)
}
