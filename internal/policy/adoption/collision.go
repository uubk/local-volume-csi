// SPDX-License-Identifier: Apache-2.0

package adoption

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// Collision is another object whose directory overlaps a PersistentVolume's: the same
// directory, one nested inside it, or one that contains it.
type Collision struct {
	// Kind is "PersistentVolume" or "LocalVolume".
	Kind string
	Name string

	// Unresolved says why the object could not be tied to exactly one node. Empty
	// when it is confirmed to be on the same node.
	Unresolved string
}

// UnknownNode is how FindCollision treats an object with an overlapping path whose
// node is not exactly one Node of this cluster.
type UnknownNode bool

const (
	// UnknownNodeCollides assumes the worst: the directory may be on this node,
	// recorded before the node was relabelled. For a caller that erases the directory
	// on the strength of the answer.
	UnknownNodeCollides UnknownNode = true

	// UnknownNodeMustMatch counts such an object only if this node is one it could be
	// on now. An object left behind by a node that is gone does not collide, since
	// paths repeat across nodes whenever upstream's pathPattern is not PV-unique. For
	// a caller that erases nothing.
	UnknownNodeMustMatch UnknownNode = false
)

// FindCollision returns an object other than pvName whose directory overlaps path on
// the node named nodeName, or nil. Objects named pvName are the PersistentVolume
// itself and the LocalVolume that describes it, never a collision.
//
// Nesting counts in both directions. A volume's project ID, limits and deletion cover
// everything below its directory, so a nested volume is erased with its parent, and
// its files are charged to whichever of the two was stamped last.
func FindCollision(
	pvName, nodeName, path string,
	otherPVs []corev1.PersistentVolume,
	otherVolumes []v1alpha1.LocalVolume,
	nodes []corev1.Node,
	allPools []v1alpha1.LocalVolumePool,
	unknown UnknownNode,
) *Collision {
	for i := range otherVolumes {
		lv := &otherVolumes[i]
		if lv.Name == pvName || !pathsOverlap(path, lv.Spec.Path) {
			continue
		}
		candidates, err := nodesOfVolume(lv, allPools, nodes)
		if collides, unresolved := onNode(nodeName, candidates, err, unknown); collides {
			return &Collision{Kind: "LocalVolume", Name: lv.Name, Unresolved: unresolved}
		}
	}
	for i := range otherPVs {
		pv := &otherPVs[i]
		otherPath := SourcePath(pv)
		if pv.Name == pvName || otherPath == "" || !pathsOverlap(path, otherPath) {
			continue
		}
		candidates, err := nodesOfPV(pv, nodes)
		if collides, unresolved := onNode(nodeName, candidates, err, unknown); collides {
			return &Collision{Kind: "PersistentVolume", Name: pv.Name, Unresolved: unresolved}
		}
	}
	return nil
}

// onNode decides whether an object that could be on any of candidates is to be
// treated as being on nodeName. err means the object names no node at all.
func onNode(nodeName string, candidates []string, err error, unknown UnknownNode) (collides bool, unresolved string) {
	if err != nil {
		return true, err.Error()
	}
	switch len(candidates) {
	case 1:
		return candidates[0] == nodeName, ""
	case 0:
		return unknown == UnknownNodeCollides, "it matches no node in this cluster; the node may have " +
			"been relabelled since the object was created"
	default:
		return unknown == UnknownNodeCollides || slices.Contains(candidates, nodeName), fmt.Sprintf(
			"it matches %d nodes (%s)", len(candidates), strings.Join(candidates, ", "))
	}
}

// pathsOverlap reports whether a and b name the same directory, or one nested inside
// the other in either direction.
func pathsOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	return a == b || pools.PathWithin(a, b) || pools.PathWithin(b, a)
}

// nodesOfVolume lists the Nodes that currently present lv's spec.nodeID under its own
// pool's nodeIdentityKey. Identity values are compared only through their own pool's
// key: two pools can use different keys, and the values of two keys are unrelated.
func nodesOfVolume(
	lv *v1alpha1.LocalVolume, allPools []v1alpha1.LocalVolumePool, nodes []corev1.Node,
) ([]string, error) {
	// A Node without the label reads back as "", so an empty identity would match
	// every one of them.
	if lv.Spec.NodeID == "" {
		return nil, fmt.Errorf("it records no node identity")
	}
	at := slices.IndexFunc(allPools, func(p v1alpha1.LocalVolumePool) bool { return p.Name == lv.Spec.PoolName })
	if at < 0 {
		return nil, fmt.Errorf("its pool %q does not exist, so its node identity %q cannot be resolved",
			lv.Spec.PoolName, lv.Spec.NodeID)
	}
	key := pools.KeyFor(&allPools[at])
	var names []string
	for i := range nodes {
		if nodes[i].Labels[key] == lv.Spec.NodeID {
			names = append(names, nodes[i].Name)
		}
	}
	slices.Sort(names)
	return names, nil
}
