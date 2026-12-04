// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// VolumesOn resolves which LocalVolumes belong to this Node, by pool:
// for each pool, the value this Node carries under the pool's identity
// key, and every volume naming that pool whose spec.nodeID
// is that value. A Node with no value under a pool's key hosts nothing
// of that pool; an empty label value matches no volume.
func VolumesOn(node *corev1.Node, poolList []v1alpha1.LocalVolumePool, volumes []v1alpha1.LocalVolume) map[string][]*v1alpha1.LocalVolume {
	identity := make(map[string]string, len(poolList)) // pool name -> this node's value
	for i := range poolList {
		if value, ok := node.Labels[pools.KeyFor(&poolList[i])]; ok && value != "" {
			identity[poolList[i].Name] = value
		}
	}
	if len(identity) == 0 {
		return nil
	}
	out := map[string][]*v1alpha1.LocalVolume{}
	for i := range volumes {
		lv := &volumes[i]
		if value, ok := identity[lv.Spec.PoolName]; ok && value == lv.Spec.NodeID {
			out[lv.Spec.PoolName] = append(out[lv.Spec.PoolName], lv)
		}
	}
	return out
}

// NodesCarrying is the names of the Nodes whose label under key is
// value; an empty value matches nothing.
func NodesCarrying(nodes []corev1.Node, key, value string) []string {
	if value == "" {
		return nil
	}
	var out []string
	for i := range nodes {
		if nodes[i].Labels[key] == value {
			out = append(out, nodes[i].Name)
		}
	}
	return out
}
