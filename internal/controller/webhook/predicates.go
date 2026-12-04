// SPDX-License-Identifier: Apache-2.0

// Package webhook implements the ValidatingWebhookConfiguration:
// the destructive-deletion guards on LocalVolume and LocalVolumePool, and
// the pool path-nesting check.
package webhook

import (
	"path/filepath"
	"strings"
)

// selectorsOverlap reports whether two node-label equality selectors can
// ever select the same node.
func selectorsOverlap(a, b map[string]string) bool {
	for key, valueA := range a {
		if valueB, ok := b[key]; ok && valueA != valueB {
			return false
		}
	}
	return true
}

// pathsNest reports whether two pool roots nest in either direction,
// treating equality as the degenerate case.
func pathsNest(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	return isUnder(b, a) || isUnder(a, b)
}

// isUnder reports whether child lies inside parent, comparing at a
// separator boundary so /data does not swallow /database.
func isUnder(child, parent string) bool {
	sep := string(filepath.Separator)
	if !strings.HasSuffix(parent, sep) {
		parent += sep
	}
	return strings.HasPrefix(child, parent)
}
