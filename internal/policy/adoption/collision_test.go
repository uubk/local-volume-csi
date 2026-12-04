// SPDX-License-Identifier: Apache-2.0

package adoption_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/adoption/adoptiontest"
)

const secondNode = "worker-08"

func nodeNamed(name string, labels map[string]string) corev1.Node {
	merged := map[string]string{"kubernetes.io/hostname": name}
	for k, v := range labels {
		merged[k] = v
	}
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: merged}}
}

// otherPV is a second legacy PV at path, bound to node.
func otherPV(path, node string) corev1.PersistentVolume {
	pv := adoptiontest.PVAtPath(path)
	pv.Name = "pvc-other"
	pv.Spec.NodeAffinity = adoptiontest.HostnameAffinity(node)
	return *pv
}

func volumeAt(name, path, nodeID, pool string) v1alpha1.LocalVolume {
	return v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.LocalVolumeSpec{NodeID: nodeID, PoolName: pool, Path: path},
	}
}

// The PV under evaluation is always adoptiontest.LegacyPV: LegacyPath on TestNode.
func TestEvaluateRefusesASharedDirectory(t *testing.T) {
	legacy := adoptiontest.LegacyPV()
	twoNodes := []corev1.Node{nodeNamed(adoptiontest.TestNode, nil), nodeNamed(secondNode, nil)}

	for _, tc := range []struct {
		name    string
		pvs     []corev1.PersistentVolume
		volumes []v1alpha1.LocalVolume
		nodes   []corev1.Node // twoNodes unless set
		want    bool          // refused with PathCollision
		names   string        // what the refusal must name
		catches string
	}{
		{
			name: "another PV at the same path on the same node",
			pvs:  []corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath, adoptiontest.TestNode)},
			want: true, names: `PersistentVolume "pvc-other"`,
			catches: "adopting both: the second record is refused at the node and deleting it erases " +
				"the first one's data",
		},
		{
			name: "the same path spelled with extra separators",
			pvs: []corev1.PersistentVolume{otherPV(
				strings.ReplaceAll(adoptiontest.LegacyPath, "/", "//")+"/", adoptiontest.TestNode)},
			want: true, names: `PersistentVolume "pvc-other"`,
			catches: "comparing the strings rather than the paths",
		},
		{
			name: "another PV nested inside",
			pvs:  []corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath+"/data", adoptiontest.TestNode)},
			want: true, names: `PersistentVolume "pvc-other"`,
			catches: "comparing for equality only: deleting the parent erases the child",
		},
		{
			name: "another PV that contains it",
			pvs:  []corev1.PersistentVolume{otherPV(adoptiontest.TestPoolPath, adoptiontest.TestNode)},
			want: true, names: `PersistentVolume "pvc-other"`,
			catches: "checking containment in one direction only",
		},
		{
			name:    "a path that merely shares a prefix",
			pvs:     []corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath+"-2", adoptiontest.TestNode)},
			catches: "a string prefix test that ignores the separator",
		},
		{
			name: "a LocalVolume at the same path on the same node",
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-other", adoptiontest.LegacyPath, adoptiontest.TestNode, adoptiontest.TestPoolName)},
			want: true, names: `LocalVolume "pvc-other"`,
			catches: "looking at PersistentVolumes only: after a swap, or once its PV is deleted, the " +
				"LocalVolume is all that names the directory",
		},
		{
			name: "the same paths on ANOTHER node",
			pvs:  []corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath, secondNode)},
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-third", adoptiontest.LegacyPath, secondNode, adoptiontest.TestPoolName)},
			catches: "comparing paths without nodes, which refuses everything upstream provisioned " +
				"under a pathPattern built from the namespace and claim name",
		},
		{
			name: "the same paths on a node that is GONE",
			pvs:  []corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath, "decommissioned")},
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-third", adoptiontest.LegacyPath, "decommissioned", adoptiontest.TestPoolName)},
			catches: "legacy GC's rule, which must assume a vanished node was relabelled because it " +
				"erases the directory; here it would block a live volume on a dead one's leftovers",
		},
		{
			name: "the PV itself and its own LocalVolume",
			pvs:  []corev1.PersistentVolume{*legacy},
			volumes: []v1alpha1.LocalVolume{
				volumeAt(legacy.Name, adoptiontest.LegacyPath, adoptiontest.TestNode, adoptiontest.TestPoolName)},
			catches: "refusing a PV over its own record, so that a crash between creating the " +
				"LocalVolume and annotating the PV could never be retried",
		},
		{
			name: "another PV at the same path with no affinity",
			pvs: func() []corev1.PersistentVolume {
				pv := otherPV(adoptiontest.LegacyPath, adoptiontest.TestNode)
				pv.Spec.NodeAffinity = nil
				return []corev1.PersistentVolume{pv}
			}(),
			want: true, names: `PersistentVolume "pvc-other"`,
			catches: "reading 'names no node' as 'on another node': a hostPath PV without affinity " +
				"can be mounted on every one of them",
		},
		{
			name: "a LocalVolume whose pool is gone",
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-other", adoptiontest.LegacyPath, adoptiontest.TestNode, "deleted-pool")},
			want: true, names: `LocalVolume "pvc-other"`,
			catches: "treating an identity that cannot be looked up as another node's",
		},
		{
			name: "a LocalVolume whose identity two nodes present, this one among them",
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-other", adoptiontest.LegacyPath, "shared", "by-rack")},
			nodes: []corev1.Node{
				nodeNamed(adoptiontest.TestNode, map[string]string{"rack": "shared"}),
				nodeNamed(secondNode, map[string]string{"rack": "shared"}),
			},
			want: true, names: `LocalVolume "pvc-other"`,
			catches: "requiring exactly one match before calling it this node",
		},
		{
			name: "a LocalVolume whose identity two OTHER nodes present",
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-other", adoptiontest.LegacyPath, "shared", "by-rack")},
			nodes: []corev1.Node{
				nodeNamed(adoptiontest.TestNode, map[string]string{"rack": "mine"}),
				nodeNamed(secondNode, map[string]string{"rack": "shared"}),
				nodeNamed("worker-09", map[string]string{"rack": "shared"}),
			},
			catches: "refusing because of an ambiguity this node is no part of",
		},
		{
			name: "a LocalVolume on this node, recorded under another pool's identity key",
			volumes: []v1alpha1.LocalVolume{
				volumeAt("pvc-other", adoptiontest.LegacyPath, "mine", "by-rack")},
			nodes: []corev1.Node{nodeNamed(adoptiontest.TestNode, map[string]string{"rack": "mine"})},
			want:  true, names: `LocalVolume "pvc-other"`,
			catches: "comparing the two volumes' identity values directly, though they are values of " +
				"different node labels",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.nodes
			if nodes == nil {
				nodes = twoNodes
			}
			byRack := adoptiontest.BasePool()
			byRack.Name = "by-rack"
			byRack.Spec.Path = "/srv/elsewhere"
			byRack.Spec.NodeIdentityKey = "rack"

			got := adoption.Evaluate(legacy, nodes,
				[]v1alpha1.LocalVolumePool{adoptiontest.BasePool(), byRack},
				adoptiontest.ReadyStatus(), tc.pvs, tc.volumes)

			if !tc.want {
				if !got.Adoptable {
					t.Fatalf("refused with %q, want adoptable (catches: %s): %s", got.Refusal, tc.catches, got.Message)
				}
				return
			}
			if got.Adoptable || got.Refusal != adoption.RefusalPathCollision {
				t.Fatalf("adoptable = %v, refusal = %q; want refused with %q (catches: %s)",
					got.Adoptable, got.Refusal, adoption.RefusalPathCollision, tc.catches)
			}
			if !strings.Contains(got.Message, tc.names) {
				t.Errorf("message does not name %s: %s", tc.names, got.Message)
			}
			if got.NodeID != "" {
				t.Errorf("NodeID = %q on a refusal, want empty", got.NodeID)
			}
		})
	}
}

// The remedies are opposites, and one of them erases the directory.
func TestCollisionMessageNeverSuggestsDeletingALocalVolume(t *testing.T) {
	legacy := adoptiontest.LegacyPV()
	evaluate := func(pvs []corev1.PersistentVolume, volumes []v1alpha1.LocalVolume) string {
		return adoption.Evaluate(legacy, adoptiontest.OneNode(),
			[]v1alpha1.LocalVolumePool{adoptiontest.BasePool()}, adoptiontest.ReadyStatus(), pvs, volumes).Message
	}
	overVolume := evaluate(nil, []v1alpha1.LocalVolume{
		volumeAt("pvc-other", adoptiontest.LegacyPath, adoptiontest.TestNode, adoptiontest.TestPoolName)})
	if !strings.Contains(overVolume, "Do not delete that LocalVolume") {
		t.Errorf("message does not warn against deleting the LocalVolume: %s", overVolume)
	}
	overPV := evaluate([]corev1.PersistentVolume{otherPV(adoptiontest.LegacyPath, adoptiontest.TestNode)}, nil)
	if !strings.Contains(overPV, "Retain") {
		t.Errorf("message does not say to set Retain before deleting the stale PersistentVolume: %s", overPV)
	}
}
