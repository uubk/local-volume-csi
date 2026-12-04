// SPDX-License-Identifier: Apache-2.0

// Package pools answers questions about which pool backs what: which pools
// a node hosts, what a pool calls node identity, whether a path lies inside
// a pool, and how much a pool can still book.
package pools

import (
	"path/filepath"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/labels"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// DefaultNodeIdentityKey mirrors the +kubebuilder:default marker on
// LocalVolumePoolSpec.NodeIdentityKey. The two are independent
// statements of one value and are pinned equal by a test.
const DefaultNodeIdentityKey = "kubernetes.io/hostname"

// KeyFor is the node label whose VALUE defines identity for this pool.
// Empty means the default; the field carries a CRD
// default, so an empty value is only reachable in memory.
func KeyFor(pool *v1alpha1.LocalVolumePool) string {
	if pool.Spec.NodeIdentityKey != "" {
		return pool.Spec.NodeIdentityKey
	}
	return DefaultNodeIdentityKey
}

// HostsNode reports whether this pool's nodeSelector selects a node with
// these labels. An empty selector selects every node.
func HostsNode(pool *v1alpha1.LocalVolumePool, nodeLabels map[string]string) bool {
	return labels.SelectorFromSet(pool.Spec.NodeSelector).Matches(labels.Set(nodeLabels))
}

// Select returns the pools whose nodeSelector matches these labels,
// sorted by name.
func Select(all []v1alpha1.LocalVolumePool, nodeLabels map[string]string) []v1alpha1.LocalVolumePool {
	var selected []v1alpha1.LocalVolumePool
	for i := range all {
		if HostsNode(&all[i], nodeLabels) {
			selected = append(selected, all[i])
		}
	}

	sort.Slice(selected, func(i, j int) bool { return selected[i].Name < selected[j].Name })
	return selected
}

// PathWithin reports whether a path lies strictly inside a pool root.
func PathWithin(poolPath, volumePath string) bool {
	prefix := filepath.Clean(poolPath)
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(filepath.Clean(volumePath), prefix)
}

// Allocatable is what a pool can still book on a node: its limit less what
// is reserved and already allocated, and never more than the filesystem has
// free. The node agent publishes it, and the controller recomputes it from
// the bookings that exist at the moment it admits one more.
func Allocatable(limitBytes, reservedBytes, allocatedBytes, availableBytes int64) int64 {
	return min(availableBytes, max(limitBytes-reservedBytes-allocatedBytes, 0))
}
