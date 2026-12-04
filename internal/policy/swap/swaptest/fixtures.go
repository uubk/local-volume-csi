// SPDX-License-Identifier: Apache-2.0

// Package swaptest holds fixture builders shared by internal/policy/swap's and
// internal/controller/swap's tests -- the ones a call-site table showed both
// halves genuinely calling. Modeled on internal/linux/quota/testutil: a normal
// (non-_test.go) package that exists only to serve tests, imported by both
// halves' test files rather than duplicated into each.
package swaptest

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
)

// Swap policy and controller fixtures share node, pool and claim identities.
const (
	TestNode     = "worker-07"
	TestPoolName = "default"
	TestPoolPath = "/var/lib/local-volume"

	// ClaimNamespace is the tenant namespace every fixture claim lives in.
	// One constant rather than a parameter on every LocalVolume fixture, so a
	// volume fixture and the claim fixture Evaluate is handed for it can
	// never silently disagree about which namespace the claim came from.
	ClaimNamespace = "tenant"

	// AnnotationSwap restates internal/policy/swap's own constant of the same
	// name and value. swaptest cannot import internal/policy/swap:
	// that package's own evaluate_test.go and replacement_test.go (INTERNAL
	// test files, package swap) import swaptest for these same fixtures, and
	// Go refuses the resulting cycle at test-compile time --
	// internal/policy/legacygc/legacygctest and
	// internal/policy/reaper/reapertest avoid the same cycle the same way.
	AnnotationSwap = "localvolume.k8s.maxf.dev/swap"
)

// ClaimUID is the UID of the claim WithSwap captures, and the one every claim
// fixture carries, so a claim built for the same volume IS the captured one. A real
// apiserver assigns its own UID on create: an envtest case that both creates a claim
// and seeds a swap points the snapshot at the created object with CapturedAs.
const ClaimUID = "99999999-8888-7777-6666-555555555555"

// CapturedAs makes claim the one lv's swap captured.
func CapturedAs(lv *v1alpha1.LocalVolume, claim *corev1.PersistentVolumeClaim) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Swap.Claim.UID = string(claim.UID)
	return lv
}

// RecreatedClaim is claim deleted and created again under the same name.
func RecreatedClaim(claim *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	claim = claim.DeepCopy()
	claim.UID = "00000000-aaaa-bbbb-cccc-dddddddddddd"
	return claim
}

// TenantClaimName is the deterministic PVC name the volume fixtures point
// spec.claim at, and the name BoundClaim's callers pass for the same volume
// -- so a row building both fixtures gets a claim that actually IS the one
// the volume names.
func TenantClaimName(volumeName string) string {
	return volumeName + "-claim"
}

// AdoptedVolume is a fully-onboarded, ready, swap-eligible Adopted volume.
// Asserting Ready and stampCompletedAt together models a volume that
// actually finished its walk, not merely a struct with the right phase
// string.
func AdoptedVolume(name string) *v1alpha1.LocalVolume {
	stamped := metav1.NewTime(time.Now().Add(-time.Hour))
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         TestNode,
			PoolName:       TestPoolName,
			Path:           TestPoolPath + "/" + name,
			RequestedBytes: 1 << 30,
			Provenance:     v1alpha1.ProvenanceAdopted,
			Claim: &v1alpha1.ClaimRef{
				Namespace: ClaimNamespace,
				Name:      TenantClaimName(name),
			},
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:            v1alpha1.VolumePhaseReady,
			StampCompletedAt: &stamped,
		},
	}
}

// SwapPool is the LocalVolumePool every volume fixture names, carrying
// identityKey as its nodeIdentityKey.
func SwapPool(identityKey string) *v1alpha1.LocalVolumePool {
	return &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: TestPoolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            TestPoolPath,
			NodeIdentityKey: identityKey,
			ProjectIDRange:  v1alpha1.ProjectIDRange{Start: 1000, End: 2000},
		},
	}
}

// WithSwap marks an otherwise-eligible volume as mid-swap, with a captured
// claim snapshot matching what StepCapture actually writes rather than an
// empty SwapSpec that merely has a non-nil pointer. Every mid-flight row
// starts from this.
func WithSwap(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	requested := metav1.NewTime(time.Now().Add(-time.Minute))
	lv.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt:   requested,
		FormerPVUID:   "11111111-2222-3333-4444-555555555555",
		ReclaimPolicy: string(corev1.PersistentVolumeReclaimDelete),
		Claim: &v1alpha1.ClaimSnapshot{
			Namespace: ClaimNamespace,
			Name:      TenantClaimName(lv.Name),
			UID:       ClaimUID,
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		},
	}
	return lv
}

// WithCapturedTenantClaim is WithSwap with a snapshot that looks like one
// capture() actually took from a live, bound tenant PVC. Everything added
// here is something capture() copies verbatim.
func WithCapturedTenantClaim(lv *v1alpha1.LocalVolume, className string) *v1alpha1.LocalVolume {
	lv = WithSwap(lv)
	filesystem := corev1.PersistentVolumeFilesystem
	snapshot := lv.Spec.Swap.Claim
	snapshot.Labels = map[string]string{"app": "postgres"}
	snapshot.Annotations = map[string]string{
		"backup.example.com/schedule":          "nightly",
		"pv.kubernetes.io/bind-completed":      "yes",
		"pv.kubernetes.io/bound-by-controller": "yes",
	}
	snapshot.Spec.VolumeName = lv.Name
	snapshot.Spec.VolumeMode = &filesystem
	snapshot.Spec.StorageClassName = &className
	return lv
}

// LegacyPV is a legacy hostPath PersistentVolume: HostPath source (what
// legacy GC measured a default v0.0.31 install emits hostPath over local),
// the swap trigger annotation, and Retain -- the reclaim policy the capture
// step requires applied and verified BEFORE capture, so a legacy PV fixture
// that defaulted to Delete would model a volume the capture step must
// refuse to have reached this far.
func LegacyPV(name, path string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{AnnotationSwap: "true"},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: path},
			},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
		},
	}
}

// WithoutTrigger strips the swap annotation from a PV -- for the StepIgnore
// row that models a legacy PV nobody has asked to swap yet.
func WithoutTrigger(pv *corev1.PersistentVolume) *corev1.PersistentVolume {
	pv = pv.DeepCopy()
	delete(pv.Annotations, AnnotationSwap)
	return pv
}

// CsiPV is the replacement PersistentVolume: CSI-sourced for this driver,
// carrying NEITHER the swap trigger NOR upstream's provisioned-by
// annotation, since a replacement built by allowlist copies neither
// forward. ReclaimPolicy is Delete, not Retain: the replacement takes the
// StorageClass's policy, not the one step 1 patched onto the legacy PV.
func CsiPV(name string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       csi.DriverName,
					VolumeHandle: name,
				},
			},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
		},
	}
}

// BoundClaim is a PersistentVolumeClaim already bound to pvName.
func BoundClaim(ns, name, pvName string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: ClaimUID},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName:  pvName,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

// PendingClaim is a freshly-created, unbound PersistentVolumeClaim.
func PendingClaim(ns, name string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: ClaimUID},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
}

// BoundClaimNotYetBound is BoundClaim with Status.Phase forced back to Pending.
func BoundClaimNotYetBound(ns, name, pvName string) *corev1.PersistentVolumeClaim {
	pvc := BoundClaim(ns, name, pvName)
	pvc.Status.Phase = corev1.ClaimPending
	return pvc
}

// TerminatingClaim is BoundClaim's PVC with a DeletionTimestamp and the
// finalizer a real cluster actually leaves on it while it terminates,
// kubernetes.io/pvc-protection -- not merely a bare DeletionTimestamp, which
// the apiserver never persists without SOME finalizer holding the object
// back (that is the entire mechanism a DeletionTimestamp models).
func TerminatingClaim(pvc *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	pvc = pvc.DeepCopy()
	now := metav1.Now()
	pvc.DeletionTimestamp = &now
	pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	return pvc
}

// PodUsing is a pod in ns referencing claim by name -- a real, if minimal,
// Pod: one container, because the apiserver rejects a PodSpec with none,
// and a fixture with no containers would model a shape no real cluster
// ever admits.
func PodUsing(ns, name, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "busybox",
			}},
			Volumes: []corev1.Volume{{
				Name: "data",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: claim,
					},
				},
			}},
		},
	}
}
