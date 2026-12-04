// SPDX-License-Identifier: Apache-2.0

package api

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
)

// TestLocalVolumeAcceptsASwapSnapshot proves the captured claim round-trips
// VERBATIM, not merely that one label key survives. It compares the whole
// ClaimSnapshot struct against the one read back, so a bug touching any
// field — namespace, name, annotations, or anything inside the embedded
// PersistentVolumeClaimSpec — fails this test rather than passing silently.
func TestLocalVolumeAcceptsASwapSnapshot(t *testing.T) {
	volume := validVolume("swap-accepts")
	claim := &v1alpha1.ClaimSnapshot{
		Namespace:   "prod",
		Name:        "data-postgres-0",
		UID:         "8f2c1b9e-0000-0000-0000-000000000002",
		Labels:      map[string]string{"app": "postgres"},
		Annotations: map[string]string{"backup.example.com/captured-at": "2026-09-08T00:00:00Z"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	want := *claim.DeepCopy()

	volume.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt:   metav1.Now(),
		FormerPVUID:   "8f2c1b9e-0000-0000-0000-000000000001",
		ReclaimPolicy: string(corev1.PersistentVolumeReclaimDelete),
		Claim:         claim,
	}
	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating a LocalVolume with a swap snapshot: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })

	var read v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &read); err != nil {
		t.Fatalf("reading it back: %v", err)
	}
	if read.Spec.Swap == nil || read.Spec.Swap.Claim == nil {
		t.Fatalf("swap snapshot did not round-trip: %+v", read.Spec.Swap)
	}
	if got := *read.Spec.Swap.Claim; !reflect.DeepEqual(want, got) {
		t.Errorf("captured claim did not round-trip verbatim — the snapshot must preserve the tenant's PVC exactly, which is the whole reason it is typed.\nwant: %+v\ngot:  %+v", want, got)
	}
}

// TestLocalVolumeStatusIsStrippedOnCreate measures the premise spec
// The property rests on a restored backup of an adopted volume arriving
// with no stampCompletedAt and therefore re-walks its tree before
// anything is enforced against it.
func TestLocalVolumeStatusIsStrippedOnCreate(t *testing.T) {
	volume := validVolume("status-stripped")
	stamped := metav1.Now()
	volume.Status.StampCompletedAt = &stamped
	volume.Status.Phase = v1alpha1.VolumePhaseReady

	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })

	var read v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &read); err != nil {
		t.Fatalf("reading it back: %v", err)
	}
	if read.Status.StampCompletedAt != nil {
		t.Fatalf("status.stampCompletedAt survived CREATE as %v; this assumes the apiserver strips status on create, and the whole argument for putting this field in status rather than spec depends on it", read.Status.StampCompletedAt)
	}
	if read.Status.Phase != "" {
		t.Errorf("status.phase survived CREATE as %q; same premise", read.Status.Phase)
	}
}

// The delete step is preconditioned on this UID, so a snapshot without one would
// describe a claim the swap can never safely delete.
func TestLocalVolumeRejectsASwapSnapshotWithoutAClaimUID(t *testing.T) {
	volume := validVolume("swap-no-claim-uid")
	volume.Spec.Swap = &v1alpha1.SwapSpec{
		RequestedAt: metav1.Now(),
		Claim:       &v1alpha1.ClaimSnapshot{Namespace: "prod", Name: "data-postgres-0"},
	}
	err := k8sClient.Create(ctx, volume)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })
	}
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.swap.claim.uid") {
		t.Fatalf("err = %v, want Invalid naming spec.swap.claim.uid", err)
	}
}
