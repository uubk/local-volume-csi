// SPDX-License-Identifier: Apache-2.0

package pools

import "testing"

func TestMissingRootAction(t *testing.T) {
	cases := []struct {
		name       string
		seenBefore bool
		volumes    int32
		want       RootAction
	}{
		{"a fresh node creates", false, 0, RootCreate},
		{"a recorded root is never recreated", true, 0, RootSeenBefore},
		{"the record outranks the volume count", true, 3, RootSeenBefore},
		{"assigned volumes refuse without a record", false, 1, RootHasVolumes},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := MissingRootAction(c.seenBefore, c.volumes); got != c.want {
				t.Errorf("MissingRootAction(%v, %d) = %d, want %d", c.seenBefore, c.volumes, got, c.want)
			}
		})
	}
}
