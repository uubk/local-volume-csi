// SPDX-License-Identifier: Apache-2.0

// Package reapertest holds the LocalVolume/LocalVolumePool/Node fixture
// builders shared by internal/policy/reaper's and internal/controller/reaper's
// test suites. It exists only to serve those tests -- the same role
// internal/linux/quota/testutil and internal/policy/legacygc/legacygctest play for
// their own packages -- and is a non-_test.go file precisely so both packages can
// import it; unexported test helpers cannot cross a package boundary.
package reapertest

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

const (
	TestNodeID   = "worker-07"
	TestPoolName = "default"
	TestPoolPath = "/var/lib/local-volume"
	// TestIdentityKey is the pool's nodeIdentityKey. The DEFAULT
	// (kubernetes.io/hostname) is deliberately NOT used, so a resolver
	// that hard-codes the default key -- or reads the Node's NAME
	// instead of its label -- fails the table rather than passing by
	// coincidence: NodeCarrying below names its Node "node-<value>",
	// never "<value>".
	TestIdentityKey = "example.com/rack-slot"

	// ConditionReady, ReasonOrphaned and FinalizerNodeCleanup restate
	// internal/policy/reaper's ConditionReady, ReasonOrphaned and
	// FinalizerNodeCleanup. This package cannot import internal/policy/reaper:
	// that package's own evaluate_test.go (an INTERNAL test file, package
	// reaper) imports reapertest for these same fixtures, and Go refuses the
	// resulting cycle at test-compile time -- internal/policy/legacygc/legacygctest
	// avoids the same cycle the same way, restating its own constants. Exported
	// so reaper's own tests can pin them back against the originals.
	ConditionReady       = "Ready"
	ReasonOrphaned       = "Orphaned"
	FinalizerNodeCleanup = "localvolume.k8s.maxf.dev/node-cleanup"
)

// OrphanVolume is a natively provisioned Ready volume on TestNodeID in
// TestPoolName, carrying the node-cleanup finalizer as every volume an
// agent has touched does, with populated status so envtest cases can
// assert the mark leaves every OTHER status field untouched.
func OrphanVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Finalizers: []string{FinalizerNodeCleanup},
		},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            TestNodeID,
			PoolName:          TestPoolName,
			Path:              TestPoolPath + "/" + name,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
			Claim:             &v1alpha1.ClaimRef{Namespace: "team-a", Name: "data-" + name, UID: "uid-" + name},
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:             v1alpha1.VolumePhaseReady,
			ProjectID:         7300,
			AppliedQuotaBytes: 1 << 30,
			ReservationBytes:  1 << 30,
			UsedBytes:         4096,
			InodesUsed:        3,
			InodeLimit:        262144,
			Conditions: []metav1.Condition{{
				Type: ConditionReady, Status: metav1.ConditionTrue, Reason: "Provisioned",
				Message: "ok", LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second)),
			}},
		},
	}
}

// WithOrphanMark is the state a previous Mark left behind: phase
// Orphaned, orphanedAt at the given instant, the condition Orphaned.
func WithOrphanMark(lv *v1alpha1.LocalVolume, at time.Time) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	stamp := metav1.NewTime(at.Truncate(time.Second))
	lv.Status.OrphanedAt = &stamp
	lv.Status.Phase = v1alpha1.VolumePhaseOrphaned
	lv.Status.Conditions = []metav1.Condition{{
		Type: ConditionReady, Status: metav1.ConditionFalse, Reason: ReasonOrphaned,
		Message: "marked by a previous pass", LastTransitionTime: stamp,
	}}
	return lv
}

func WithPhase(lv *v1alpha1.LocalVolume, phase v1alpha1.VolumePhase) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Status.Phase = phase
	return lv
}

// WithDeletionRequested is the shape DeleteVolume (or kubectl delete)
// leaves: a deletionTimestamp with the finalizer still holding. For the
// pure table only -- a real apiserver sets the timestamp itself.
func WithDeletionRequested(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	now := metav1.Now()
	lv.DeletionTimestamp = &now
	return lv
}

// CleanupRecord is the shape internal/controller/legacygc/reconciler.go creates:
// legacyCleanup true, Account, Native, no claim, finalizer set at
// creation, and -- because GC deletes it in the same pass -- a deletion
// already requested.
func CleanupRecord(name string) *v1alpha1.LocalVolume {
	lv := WithDeletionRequested(OrphanVolume(name))
	lv.Spec.LegacyCleanup = true
	lv.Spec.QuotaMode = v1alpha1.QuotaModeAccount
	lv.Spec.Claim = nil
	lv.Status = v1alpha1.LocalVolumeStatus{Phase: v1alpha1.VolumePhaseReleasing}
	return lv
}

// TestPool is TestPoolName with the given policy and grace, under
// TestIdentityKey. A nil grace models an omitted field (GraceFor reads
// the default).
func TestPool(policy v1alpha1.OrphanPolicy, grace *time.Duration) *v1alpha1.LocalVolumePool {
	pool := &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: TestPoolName},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            TestPoolPath,
			NodeIdentityKey: TestIdentityKey,
			ProjectIDRange:  v1alpha1.ProjectIDRange{Start: 1000, End: 2000},
			OrphanPolicy:    policy,
		},
	}
	if grace != nil {
		pool.Spec.OrphanGracePeriod = &metav1.Duration{Duration: *grace}
	}
	return pool
}

func Duration(d time.Duration) *time.Duration { return &d }

// NodeCarrying is a Node named "node-<value>" whose TestIdentityKey
// label is value. The NAME differs from the VALUE on purpose (see
// TestIdentityKey).
func NodeCarrying(name, value string) corev1.Node {
	labels := map[string]string{"kubernetes.io/hostname": name}
	if value != "" {
		labels[TestIdentityKey] = value
	}
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}
