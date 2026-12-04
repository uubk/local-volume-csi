// SPDX-License-Identifier: Apache-2.0

// Package retainedtest holds the retained subsystem's fixture builders
// shared by internal/policy/retained's unit tests and
// internal/controller/retained's envtest suite. It is a normal
// (non-test) package, the same shape as internal/linux/quota/testutil,
// so both halves' _test.go files can import one definition rather than
// carry two copies.
package retainedtest

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/csi"
)

const (
	testNodeID   = "worker-01"
	testPoolName = "default"
	testPoolPath = "/var/lib/local-volume"
	// ClaimNS is the fixtures' shared claim namespace.
	ClaimNS = "team-a"
	// OriginalUID is the claim UID ReadyVolume's spec.claim carries. Every
	// PV fixture whose claimRef should DIFFER from spec.claim uses a
	// different literal, so a test can tell "refreshed from the PV" from
	// "left alone".
	OriginalUID = "uid-original"
)

// ReadyVolume is a natively provisioned, Enforce, Ready volume bound to
// claim team-a/data-<name>, the shape CreateVolume plus one node
// reconcile leaves behind. Status is populated so the envtest cases can
// assert the mark leaves every OTHER status field untouched.
func ReadyVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            testNodeID,
			PoolName:          testPoolName,
			Path:              testPoolPath + "/" + name,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
			Claim:             &v1alpha1.ClaimRef{Namespace: ClaimNS, Name: "data-" + name, UID: OriginalUID},
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:             v1alpha1.VolumePhaseReady,
			ProjectID:         7200,
			AppliedQuotaBytes: 1 << 30,
			ReservationBytes:  1 << 30,
			UsedBytes:         4096,
			InodesUsed:        3,
			InodeLimit:        262144,
		},
	}
}

// AdoptedVolume is ReadyVolume with Adopted provenance -- the record
// internal/controller/adoption creates for a legacy PV.
func AdoptedVolume(name string) *v1alpha1.LocalVolume {
	lv := ReadyVolume(name)
	lv.Spec.Provenance = v1alpha1.ProvenanceAdopted
	lv.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	return lv
}

// WithMark sets status.retainedAt (a fixed, non-zero instant) and
// status.formerClaim, the state a previous Mark left behind.
func WithMark(lv *v1alpha1.LocalVolume, former *v1alpha1.ClaimRef) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	at := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	lv.Status.RetainedAt = &at
	lv.Status.FormerClaim = former
	return lv
}

// WithSwapInFlight is the state between capture and claim recreation: a snapshot
// present, completedAt unset -- the same predicate the delete
// guard row (internal/controller/webhook/localvolume.go, ValidateDelete) keys on.
func WithSwapInFlight(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Provenance = v1alpha1.ProvenanceAdopted
	// The minimum valid snapshot, in the shape swaptest.WithSwap
	// builds -- an empty ClaimSnapshot would fail the
	// CRD's schema on the envtest apiserver.
	lv.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt:   metav1.NewTime(time.Now().Add(-time.Minute)),
		FormerPVUID:   "11111111-2222-3333-4444-555555555555",
		ReclaimPolicy: string(corev1.PersistentVolumeReclaimDelete),
		Claim: &v1alpha1.ClaimSnapshot{
			Namespace: ClaimNS,
			Name:      "data-" + lv.Name,
			UID:       "99999999-8888-7777-6666-555555555555",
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

// PVIn is a CSI PersistentVolume for this driver in the given phase and
// reclaim policy, with NO claimRef. Add one with WithClaimRef.
func PVIn(name string, phase corev1.PersistentVolumePhase, policy corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: csi.DriverName, VolumeHandle: name},
			},
			PersistentVolumeReclaimPolicy: policy,
		},
		Status: corev1.PersistentVolumeStatus{Phase: phase},
	}
}

// LegacyPV is upstream local-path-provisioner's shape: a hostPath
// source, provisioned-by rancher.io/local-path, NO csi block -- a PV
// this driver did not provision and nothing will ever delete while an
// adopted record names it.
func LegacyPV(name string, phase corev1.PersistentVolumePhase, policy corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "rancher.io/local-path"},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: testPoolPath + "/" + name + "_team-a_data-" + name},
			},
			PersistentVolumeReclaimPolicy: policy,
		},
		Status: corev1.PersistentVolumeStatus{Phase: phase},
	}
}

// WithClaimRef sets spec.claimRef. An empty uid models the pre-bound
// shape kube-controller-manager's unbindVolume leaves ("clear only the
// binding UID") and an admin's `claimRef.uid` clear; a non-empty one
// models a bound or released claim.
func WithClaimRef(pv *corev1.PersistentVolume, ns, name, uid string) *corev1.PersistentVolume {
	pv = pv.DeepCopy()
	pv.Spec.ClaimRef = &corev1.ObjectReference{
		Kind: "PersistentVolumeClaim", Namespace: ns, Name: name, UID: types.UID(uid),
	}
	return pv
}
