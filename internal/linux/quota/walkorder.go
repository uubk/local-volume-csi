// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"path/filepath"
	"strings"
)

// CompareWalkOrder reports whether a precedes b in filepath.WalkDir's
// traversal order. Both are paths RELATIVE to the walk root, as
// filepath.Rel produces them, so the root itself is ".".
func CompareWalkOrder(a, b string) int {
	if a == b {
		return 0
	}
	if a == "." {
		return -1
	}
	if b == "." {
		return 1
	}

	as := strings.Split(a, string(filepath.Separator))
	bs := strings.Split(b, string(filepath.Separator))

	for i := 0; i < len(as) && i < len(bs); i++ {
		if as[i] != bs[i] {
			if as[i] < bs[i] {
				return -1
			}
			return 1
		}
	}

	// Every shared component matched, so one is an ancestor of the
	// other. WalkDir is pre-order: the ancestor is emitted first.
	if len(as) < len(bs) {
		return -1
	}
	return 1
}
