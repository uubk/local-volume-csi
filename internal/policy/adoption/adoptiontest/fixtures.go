// SPDX-License-Identifier: Apache-2.0

// Package adoptiontest holds the PersistentVolume/Node/Pool/LocalVolumeNode
// fixture builders shared by internal/policy/adoption's and
// internal/controller/adoption's test suites. It exists only to serve
// those tests -- the same role internal/linux/quota/testutil plays for its
// own package -- and is a non-_test.go file precisely so both packages can
// import it; unexported test helpers cannot cross a package boundary.
package adoptiontest

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Fixture constants. Every builder below reuses these unless its own name
// says otherwise -- that is the point: each fixture states only its own
// deviation from this baseline.
const (
	TestNode     = "worker-07"
	TestPoolName = "default"
	TestPoolPath = "/var/lib/local-volume"

	// LegacyPath is shaped.1: upstream's directory name
	// is "<pvName>_<namespace>_<pvcName>", not derivable from the pool
	// root and the PV name.
	LegacyPath = TestPoolPath + "/pvc-8076-00a0-4d3e-8ab0-2db7c6521a10_default_legacy-onxfs"
)

func HostnameAffinity(nodeName string) *corev1.VolumeNodeAffinity {
	return &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}},
					},
				},
			},
		},
	}
}

// BasePV is a legacy PV shape with no source set: affinity to worker-07,
// a 1Gi capacity, and nothing else. Every PV fixture below builds on it.
func BasePV(name string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:     corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			NodeAffinity: HostnameAffinity(TestNode),
		},
	}
}

// LegacyPV carries spec.hostPath, measured as
// upstream's actual shape: type DirectoryOrCreate, not spec.local.
func LegacyPV() *corev1.PersistentVolume {
	pv := BasePV("pvc-8076-00a0-4d3e-8ab0-2db7c6521a10")
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	pv.Spec.HostPath = &corev1.HostPathVolumeSource{
		Path: LegacyPath,
		Type: &dirOrCreate,
	}
	return pv
}

// NFSPV carries neither hostPath nor local: not a legacy local-path PV
// at all.
func NFSPV() *corev1.PersistentVolume {
	pv := BasePV("pvc-nfs")
	pv.Spec.NFS = &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/export/legacy"}
	return pv
}

// PVAtPath is LegacyPV with its hostPath.Path overridden -- used for the
// containment rows.
func PVAtPath(path string) *corev1.PersistentVolume {
	pv := LegacyPV()
	pv.Spec.HostPath.Path = path
	return pv
}

// OneNode carries only the default identity label (kubernetes.io/hostname).
func OneNode() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   TestNode,
				Labels: map[string]string{"kubernetes.io/hostname": TestNode},
			},
		},
	}
}

func BasePool() v1alpha1.LocalVolumePool {
	return v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: TestPoolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path: TestPoolPath,
		},
	}
}

func ReadyStatus() map[string]*v1alpha1.LocalVolumeNode {
	return map[string]*v1alpha1.LocalVolumeNode{
		TestNode: {
			ObjectMeta: metav1.ObjectMeta{Name: TestNode},
			Status: v1alpha1.LocalVolumeNodeStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Healthy", Message: "node is healthy"},
				},
				Pools: []v1alpha1.PoolStatus{
					{Name: TestPoolName, Path: TestPoolPath},
				},
			},
		},
	}
}
