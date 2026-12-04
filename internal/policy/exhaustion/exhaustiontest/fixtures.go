// SPDX-License-Identifier: Apache-2.0

// Package exhaustiontest holds the exhaustion subsystem's fixture
// builders shared by internal/policy/exhaustion's unit tests and
// internal/controller/exhaustion's envtest suite. It is a normal
// (non-test) package, the same shape as internal/linux/quota/testutil,
// so both halves' _test.go files can import one definition rather than
// carry two copies.
package exhaustiontest

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const (
	TestNodeID = "worker-07"
	// TestPoolPath is the fixtures' shared pool path.
	TestPoolPath = "/var/lib/local-volume"
	// TestIdentityKey is NOT the default key, so an implementation that
	// reads the Node's NAME or hard-codes kubernetes.io/hostname fails
	// the table rather than passing by coincidence.
	TestIdentityKey = "example.com/rack-slot"
)

// TestPool is a LocalVolumePool named name under TestIdentityKey and
// TestPoolPath, with the given exhaustion policy.
func TestPool(name string, policy *v1alpha1.ExhaustionPolicy) *v1alpha1.LocalVolumePool {
	return &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            TestPoolPath,
			NodeIdentityKey: TestIdentityKey,
			ProjectIDRange:  v1alpha1.ProjectIDRange{Start: 1000, End: 2000},
			Exhaustion:      policy,
		},
	}
}

// NodeCarrying is a Node named name whose TestIdentityKey label is
// value; an empty value yields a Node with no label under the key.
func NodeCarrying(name, value string) *corev1.Node {
	labels := map[string]string{"kubernetes.io/hostname": name}
	if value != "" {
		labels[TestIdentityKey] = value
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

// ReadyVolume is a natively provisioned, Enforce, Ready volume of
// requested bytes on TestNodeID in poolName, with a claim.
func ReadyVolume(name, poolName string, requested, used int64) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID: TestNodeID, PoolName: poolName, Path: TestPoolPath + "/" + name,
			RequestedBytes: requested, OvercommitPercent: 100,
			QuotaMode: v1alpha1.QuotaModeEnforce, Provenance: v1alpha1.ProvenanceNative,
			Claim: &v1alpha1.ClaimRef{Namespace: "team-a", Name: "data-" + name, UID: "claim-" + name},
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase: v1alpha1.VolumePhaseReady, ProjectID: 7300,
			AppliedQuotaBytes: requested, ReservationBytes: requested,
			UsedBytes: used, InodesUsed: 3, InodeLimit: 262144, AppliedMode: "0777",
		},
	}
}

// WithPhase returns a copy of lv with its phase set to phase.
func WithPhase(lv *v1alpha1.LocalVolume, phase v1alpha1.VolumePhase) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Status.Phase = phase
	return lv
}

// WithRetained returns a copy of lv in phase Retained, with RetainedAt
// stamped and FormerClaim carried over from Spec.Claim.
func WithRetained(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = WithPhase(lv, v1alpha1.VolumePhaseRetained)
	now := metav1.Now()
	lv.Status.RetainedAt = &now
	lv.Status.FormerClaim = lv.Spec.Claim
	return lv
}

// WithProvenance returns a copy of lv with its provenance set to p.
func WithProvenance(lv *v1alpha1.LocalVolume, p v1alpha1.Provenance) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Provenance = p
	return lv
}

// OurTaint is a Taint under key, for pool, added at the given time. key
// is a parameter rather than exhaustion.TaintKey so this package does
// not import internal/policy/exhaustion -- its own tests import THIS
// package, and that would be an import cycle (Go refuses it even
// though the two "exhaustion" package variants -- test and non-test --
// are not really the same graph node).
func OurTaint(key string, effect corev1.TaintEffect, pool string, added time.Time) *corev1.Taint {
	t := metav1.NewTime(added)
	return &corev1.Taint{Key: key, Value: pool, Effect: effect, TimeAdded: &t}
}
