// SPDX-License-Identifier: Apache-2.0

package pools

// RootAction is what the node agent does about a pool root that does not
// exist on its node.
type RootAction int

const (
	// RootCreate creates the root, subject to the kernel-side checks on its
	// parent.
	RootCreate RootAction = iota
	// RootSeenBefore refuses: this node has had the root before, so its
	// disappearance means the wrong filesystem is mounted or the directory
	// was removed, and an empty replacement would hide that.
	RootSeenBefore
	// RootHasVolumes refuses: volumes are assigned to this pool on this
	// node, so their data was under the missing root.
	RootHasVolumes
)

// MissingRootAction decides whether a missing pool root may be created.
// seenBefore is whether the node's status records the root's path, and
// volumes is how many LocalVolumes are assigned to the pool on this node.
func MissingRootAction(seenBefore bool, volumes int32) RootAction {
	switch {
	case seenBefore:
		return RootSeenBefore
	case volumes > 0:
		return RootHasVolumes
	default:
		return RootCreate
	}
}
