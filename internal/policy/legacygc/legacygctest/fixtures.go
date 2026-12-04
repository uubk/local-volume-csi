// SPDX-License-Identifier: Apache-2.0

// Package legacygctest holds the PersistentVolume/Pool/LocalVolume fixture
// builders shared by internal/policy/legacygc's and internal/controller/legacygc's
// test suites. It exists only to serve those tests -- the same role
// internal/linux/quota/testutil and internal/policy/adoption/adoptiontest play for
// their own packages -- and is a non-_test.go file precisely so both packages can
// import it; unexported test helpers cannot cross a package boundary.
package legacygctest

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Fixture constants, modeled on internal/policy/adoption/adoptiontest's so the
// packages agree about pool shape -- in particular so LegacyPath is genuinely
// INSIDE TestPoolPath, or a happy-path row would silently become a containment
// refusal.
const (
	TestNode     = "worker-07"
	TestPoolName = "default"
	TestPoolPath = "/var/lib/local-volume"

	LegacyPVName = "pvc-8076-00a0-4d3e-8ab0-2db7c6521a10"
	// LegacyPath is shaped.1: upstream's directory name is
	// "<pvName>_<namespace>_<pvcName>", not derivable from the pool root and the
	// PV name -- and it lives INSIDE TestPoolPath.
	LegacyPath = TestPoolPath + "/" + LegacyPVName + "_default_legacy-pvc"

	// AnnotationProvisionedBy and ProvisionerLocalPath restate
	// internal/policy/legacygc's own constants of the same name and value.
	// legacygctest cannot import internal/policy/legacygc: that package's own
	// evaluate_test.go (an INTERNAL test file, package legacygc) imports
	// legacygctest for these same fixtures, and Go refuses the resulting
	// cycle at test-compile time -- internal/policy/adoption/adoptiontest
	// avoids the same cycle the same way.
	AnnotationProvisionedBy = "pv.kubernetes.io/provisioned-by"
	ProvisionerLocalPath    = "rancher.io/local-path"
)

// HostnameAffinity builds a required node affinity pinning a PV to nodeName.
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

// ReleasedDeletePolicy is Released + reclaimPolicy Delete + upstream's
// provisioned-by annotation -- the shape legacy GC targets.
func ReleasedDeletePolicy(pv *corev1.PersistentVolume) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationProvisionedBy] = ProvisionerLocalPath
	pv.Status.Phase = corev1.VolumeReleased
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
}

// ReleasedRetainPolicy is Released under reclaimPolicy Retain -- exactly
// what the migration runbook tells operators to patch onto a PV they want
// PROTECTED.
func ReleasedRetainPolicy(pv *corev1.PersistentVolume) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationProvisionedBy] = ProvisionerLocalPath
	pv.Status.Phase = corev1.VolumeReleased
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
}

// BoundDeletePolicy is Bound under reclaimPolicy Delete -- a volume a
// workload is currently writing to.
func BoundDeletePolicy(pv *corev1.PersistentVolume) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationProvisionedBy] = ProvisionerLocalPath
	pv.Status.Phase = corev1.VolumeBound
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
}

// ProvisionedBy sets the provisioned-by annotation to some OTHER
// provisioner's name -- checking the annotation's VALUE, not merely its
// presence, is the point of the callers that use this.
func ProvisionedBy(name string) func(*corev1.PersistentVolume) {
	return func(pv *corev1.PersistentVolume) {
		if pv.Annotations == nil {
			pv.Annotations = map[string]string{}
		}
		pv.Annotations[AnnotationProvisionedBy] = name
	}
}

// AtPath overrides the PV's hostPath source path.
func AtPath(path string) func(*corev1.PersistentVolume) {
	return func(pv *corev1.PersistentVolume) {
		pv.Spec.HostPath.Path = path
	}
}

// Named overrides metadata.name, for multi-PV fixtures.
func Named(name string) func(*corev1.PersistentVolume) {
	return func(pv *corev1.PersistentVolume) {
		pv.Name = name
	}
}

// LegacyPV is a bare PV shape with no phase, reclaim policy or annotation set, so
// every caller states its own state explicitly rather than inheriting a default
// that would make it pass without exercising the gate it names.
func LegacyPV(opts ...func(*corev1.PersistentVolume)) *corev1.PersistentVolume {
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: LegacyPVName},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:     corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			NodeAffinity: HostnameAffinity(TestNode),
		},
	}
	// HostPath is a promoted field and cannot be set inside the struct literal above under
	// this module's language version.
	pv.Spec.HostPath = &corev1.HostPathVolumeSource{
		Path: LegacyPath,
		Type: &dirOrCreate,
	}
	for _, opt := range opts {
		opt(pv)
	}
	return pv
}

// PoolWithGC is a pool at LegacyPath's containing root, with policy set
// explicitly.
func PoolWithGC(policy v1alpha1.LegacyGCPolicy) v1alpha1.LocalVolumePool {
	return v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: TestPoolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:           TestPoolPath,
			LegacyGCPolicy: policy,
		},
	}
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

// ReadyStatus reports TestNode Ready and serving TestPoolName -- the
// health adoption.Evaluate's poolServing gate requires.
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

// AdoptedVolume is a LocalVolume that is NOT one of GC's own records --
// spec.legacyCleanup is set EXPLICITLY false, so this fixture models
// "adopted" rather than merely omitting the field, which would model
// neither state and let the interlock row pass for the wrong reason.
func AdoptedVolume() *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: LegacyPVName},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         TestNode,
			PoolName:       TestPoolName,
			Path:           LegacyPath,
			RequestedBytes: 1 << 30,
			Provenance:     v1alpha1.ProvenanceAdopted,
			LegacyCleanup:  false,
		},
	}
}
