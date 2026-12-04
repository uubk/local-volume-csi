// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/uubk/local-volume-csi/internal/csi"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/legacygc"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
	"github.com/uubk/local-volume-csi/internal/policy/swap/swaptest"
)

// TestReplacementCarriesOnlyAllowlistedMetadata pins the allowlist: what must not
// survive is the legacy VALUE of
// pv.kubernetes.io/provisioned-by, not the key. legacygc.Ours
// (internal/policy/legacygc/evaluate.go) compares
// annotations[AnnotationProvisionedBy] against ProvisionerLocalPath, so
// the key alone was never the hazard -- and forbidding it outright cost
// the replacement its reclaim path entirely (see
// TestReplacementIsReclaimableAndInvisibleToLegacyGC below).
func TestReplacementCarriesOnlyAllowlistedMetadata(t *testing.T) {
	volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")
	// A UID on the CR, and it is load-bearing rather than decoration.
	// Measured, not assumed: without it the claimRef assertion at the end
	// of this test passes against a BuildReplacement that populates
	// ClaimRef.UID from volume.UID. The snapshot's own UID, the other one
	// to hand, belongs to the deleted claim and is set by the fixture.
	volume.UID = "11111111-2222-3333-4444-555555555555"

	pv := BuildReplacement(volume, swaptest.SwapPool(pools.DefaultNodeIdentityKey))

	for _, forbidden := range []string{
		AnnotationSwap,
		AnnotationSwappedAt,
		adoption.AnnotationAdopt,
	} {
		if _, present := pv.Annotations[forbidden]; present {
			t.Errorf("replacement PV carries %q; it must not -- see this test's doc comment "+
				"for what each one breaks", forbidden)
		}
	}

	// THE ALLOWLIST AS AN EXACT SET, not a subset check: this is what
	// makes the mechanism positive. A denylist-shaped test passes any key
	// nobody enumerated; this one fails on every key that is not
	// deliberately here.
	want := map[string]string{legacygc.AnnotationProvisionedBy: csi.DriverName}
	if len(pv.Annotations) != len(want) {
		t.Errorf("replacement PV carries annotations %v, want exactly %v; any extra entry is "+
			"something BuildReplacement added without a reader in this tree", pv.Annotations, want)
	}
	for key, value := range want {
		if got := pv.Annotations[key]; got != value {
			t.Errorf("replacement PV's %s = %q, want %q -- findDeletablePlugin (the vendored "+
				"k3s 1.27.4 tree, pkg/controller/volume/persistentvolume/pv_controller.go) "+
				"stands kube-controller-manager down only when this names a non-in-tree "+
				"provisioner, and external-provisioner reclaims only what names ITS driver",
				key, got, value)
		}
	}

	if pv.Name != volume.Name {
		t.Errorf("replacement PV is named %q, want %q: LocalVolume.Name == "+
			"PersistentVolume.Name is the invariant, and ValidateDelete "+
			"(internal/controller/webhook/localvolume.go) resolves the backing PV by that name alone",
			pv.Name, volume.Name)
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != csi.DriverName {
		t.Fatalf("replacement is not a CSI volume for this driver: %+v", pv.Spec)
	}
	if pv.Spec.CSI.VolumeHandle != volume.Name {
		t.Errorf("volumeHandle = %q, want %q -- ownedVolume (internal/node/csi/info.go) "+
			"resolves the handle to a LocalVolume BY NAME, so any other value makes every "+
			"NodeGetVolumeStats and NodePublishVolume for this volume fail NotFound",
			pv.Spec.CSI.VolumeHandle, volume.Name)
	}
	if pv.Spec.CSI.VolumeAttributes != nil {
		t.Errorf("volumeAttributes = %v, want none: awaitAndRespond "+
			"(internal/controller/csi/create.go) returns VolumeContext deliberately empty, so a "+
			"natively provisioned PV carries none", pv.Spec.CSI.VolumeAttributes)
	}
	if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != "" {
		t.Errorf("claimRef must be pre-bound WITHOUT a UID (%+v): the PVC does not exist yet at "+
			"step 4, and IsVolumeBoundToClaim "+
			"(k8s.io/component-helpers/storage/volume/pv_helpers.go) skips the UID comparison "+
			"only while it is empty -- which is what lets the claim recreated at step 5 bind to "+
			"this PV while stopping any other pending claim stealing it", pv.Spec.ClaimRef)
	}
}

// TestReplacementDerivesEverySpecFieldFromTheCRAndTheSnapshot walks the
// fields the allowlist test above does not, one source at a time. Each is
// a silent failure of its own: a wrong capacity or accessMode is a
// binding that never happens, and a wrong reclaim policy is either a
// leaked directory or a deleted one.
func TestReplacementDerivesEverySpecFieldFromTheCRAndTheSnapshot(t *testing.T) {
	volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")
	// Not 1Gi, and deliberately different from the snapshot's own 1Gi
	// request: expansion changes spec.requestedBytes
	// (api/v1alpha1/localvolume_types.go) without rewriting the captured
	// claim, so a replacement built from the snapshot's request instead
	// would silently shrink an expanded volume back.
	volume.Spec.RequestedBytes = 3 << 30

	pv := BuildReplacement(volume, swaptest.SwapPool(pools.DefaultNodeIdentityKey))

	want := resource.NewQuantity(3<<30, resource.BinarySI)
	if got := pv.Spec.Capacity[corev1.ResourceStorage]; got.Cmp(*want) != 0 {
		t.Errorf("capacity = %s, want %s (from spec.requestedBytes, not the captured request)",
			got.String(), want.String())
	}

	snapshot := volume.Spec.Swap.Claim
	if len(pv.Spec.AccessModes) != 1 || pv.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("accessModes = %v, want the captured claim's %v",
			pv.Spec.AccessModes, snapshot.Spec.AccessModes)
	}
	if pv.Spec.VolumeMode == nil || *pv.Spec.VolumeMode != corev1.PersistentVolumeFilesystem {
		t.Errorf("volumeMode = %v, want the captured claim's Filesystem", pv.Spec.VolumeMode)
	}
	if pv.Spec.StorageClassName != "local-path" {
		t.Errorf("storageClassName = %q, want the captured claim's %q; checkVolumeSatisfyClaim "+
			"(the vendored k3s 1.27.4 tree, pkg/controller/volume/persistentvolume/"+
			"pv_controller.go) refuses a mismatch outright",
			pv.Spec.StorageClassName, "local-path")
	}
	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("reclaimPolicy = %q, want %q -- it is resolved at capture and stored as a "+
			"string, so this is the conversion site",
			pv.Spec.PersistentVolumeReclaimPolicy, corev1.PersistentVolumeReclaimDelete)
	}
	if pv.Spec.ClaimRef.Namespace != snapshot.Namespace || pv.Spec.ClaimRef.Name != snapshot.Name {
		t.Errorf("claimRef names %s/%s, want the snapshot's %s/%s",
			pv.Spec.ClaimRef.Namespace, pv.Spec.ClaimRef.Name, snapshot.Namespace, snapshot.Name)
	}
	if len(pv.Spec.MountOptions) != 0 {
		t.Errorf("mountOptions = %v, want none: rejectMountFlags "+
			"(internal/node/csi/publish.go) refuses a non-empty mount_flags outright, so any "+
			"value here fails every NodePublishVolume for this volume", pv.Spec.MountOptions)
	}
}

// TestReplacementNodeAffinityUsesThePoolsResolvedIdentityKey is the
// pinning. Placement.Topology (internal/controller/csi/placement.go) says
// what a wrong key costs and it is not a loud failure: "a wrong key here
// does not fail loudly, it produces a PV that every node satisfies".
func TestReplacementNodeAffinityUsesThePoolsResolvedIdentityKey(t *testing.T) {
	for _, tc := range []struct {
		name        string
		identityKey string
		wantKey     string
	}{
		{
			name:        "the default key, which is what a stored pool carries",
			identityKey: pools.DefaultNodeIdentityKey,
			wantKey:     pools.DefaultNodeIdentityKey,
		},
		{
			name:        "a custom key, which must appear verbatim",
			identityKey: "topology.example.com/rack",
			wantKey:     "topology.example.com/rack",
		},
		{
			name:        "an unset key resolves through KeyFor, never reaching the PV empty",
			identityKey: "",
			wantKey:     pools.DefaultNodeIdentityKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")

			pv := BuildReplacement(volume, swaptest.SwapPool(tc.identityKey))

			if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
				t.Fatalf("replacement PV has no required node affinity: %+v", pv.Spec.NodeAffinity)
			}
			terms := pv.Spec.NodeAffinity.Required.NodeSelectorTerms
			if len(terms) != 1 || len(terms[0].MatchExpressions) != 1 {
				t.Fatalf("want exactly one term with one match expression, got %+v", terms)
			}
			expression := terms[0].MatchExpressions[0]
			if expression.Key != tc.wantKey {
				t.Errorf("nodeAffinity key = %q, want %q", expression.Key, tc.wantKey)
			}
			if expression.Operator != corev1.NodeSelectorOpIn {
				t.Errorf("nodeAffinity operator = %q, want In", expression.Operator)
			}
			if len(expression.Values) != 1 || expression.Values[0] != swaptest.TestNode {
				t.Errorf("nodeAffinity values = %v, want [%s] from spec.nodeID",
					expression.Values, swaptest.TestNode)
			}
		})
	}
}

// TestRecreatedClaimDropsOnlyTheBindingControlAnnotations is the claim
// half of the class of failure, and the design gives it no
// rule of its own -- BindingControlAnnotations (replacement.go) is where
// that gap is answered and this is what pins it.
func TestRecreatedClaimDropsOnlyTheBindingControlAnnotations(t *testing.T) {
	volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")

	claim := BuildRecreatedClaim(volume)

	for _, forbidden := range BindingControlAnnotations() {
		if _, present := claim.Annotations[forbidden]; present {
			t.Errorf("recreated claim carries %q; replaying it routes the binder past the "+
				"unbound path this claim actually needs", forbidden)
		}
	}
	if got := claim.Annotations["backup.example.com/schedule"]; got != "nightly" {
		t.Errorf("recreated claim lost the tenant's own annotation "+
			"backup.example.com/schedule = %q, want \"nightly\"; the snapshot exists to "+
			"replay the tenant's object verbatim and only the control plane's binding "+
			"bookkeeping is filtered", got)
	}
	if got := claim.Labels["app"]; got != "postgres" {
		t.Errorf("recreated claim lost tenant label app=%q; the snapshot is typed precisely so "+
			"this is checkable", got)
	}
	if claim.Spec.VolumeName != volume.Name {
		t.Errorf("recreated claim names volume %q, want %q: ClaimSnapshot.Spec's doc "+
			"(api/v1alpha1/localvolume_types.go) says volumeName is overwritten at replay "+
			"time, and syncUnboundClaim's non-empty branch is what binds without waiting for "+
			"a pod to be scheduled", claim.Spec.VolumeName, volume.Name)
	}
	if claim.Namespace != swaptest.ClaimNamespace || claim.Name != swaptest.TenantClaimName(volume.Name) {
		t.Errorf("recreated claim is %s/%s, want the snapshot's %s/%s",
			claim.Namespace, claim.Name, swaptest.ClaimNamespace, swaptest.TenantClaimName(volume.Name))
	}
	if claim.UID != "" || len(claim.Finalizers) != 0 {
		t.Errorf("recreated claim carries uid %q and finalizers %v; the snapshot's UID is "+
			"the deleted claim's and it captures no finalizers, so neither belongs here",
			claim.UID, claim.Finalizers)
	}
}

// TestBuildersDoNotAliasTheLocalVolume guards the mutation that would not
// show up in any assertion above: a builder returning maps and slices
// that share backing memory with volume.Spec.Swap. capture()
// (internal/controller/swap/reconciler.go) deep-copies the claim spec on the way IN for this same
// reason, and the StepComplete clears the snapshot on the
// object these builders were handed.
func TestBuildersDoNotAliasTheLocalVolume(t *testing.T) {
	volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")
	snapshot := volume.Spec.Swap.Claim

	pv := BuildReplacement(volume, swaptest.SwapPool(pools.DefaultNodeIdentityKey))
	claim := BuildRecreatedClaim(volume)

	claim.Labels["app"] = "mutated"
	claim.Annotations["backup.example.com/schedule"] = "mutated"
	claim.Spec.AccessModes[0] = corev1.ReadWriteMany
	pv.Spec.AccessModes[0] = corev1.ReadOnlyMany
	if pv.Spec.VolumeMode != nil {
		*pv.Spec.VolumeMode = corev1.PersistentVolumeBlock
	}

	if got := snapshot.Labels["app"]; got != "postgres" {
		t.Errorf("mutating the recreated claim's labels changed the snapshot's to %q", got)
	}
	if got := snapshot.Annotations["backup.example.com/schedule"]; got != "nightly" {
		t.Errorf("mutating the recreated claim's annotations changed the snapshot's to %q", got)
	}
	if snapshot.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("mutating a built object's accessModes changed the snapshot's to %q",
			snapshot.Spec.AccessModes[0])
	}
	if snapshot.Spec.VolumeMode == nil || *snapshot.Spec.VolumeMode != corev1.PersistentVolumeFilesystem {
		t.Errorf("mutating the replacement PV's volumeMode changed the snapshot's to %v",
			snapshot.Spec.VolumeMode)
	}
}

// TestReplacementIsReclaimableAndInvisibleToLegacyGC is the composition
// property the allowlist rests on, and it spans two
// packages, so it is asserted here rather than reasoned about in a
// comment. Carrying pv.kubernetes.io/provisioned-by is what gives the
// replacement a reclaim path at all -- findDeletablePlugin (the vendored
// k3s 1.27.4 tree, pkg/controller/volume/persistentvolume/pv_controller.go)
// stands kube-controller-manager down for a non-in-tree provisioner and
// leaves the delete to external-provisioner, where WITHOUT the annotation
// it falls through to FindDeletablePluginBySpec on a CSI spec, finds no
// plugin, and deleteVolumeOperation marks the PV Failed forever.
func TestReplacementIsReclaimableAndInvisibleToLegacyGC(t *testing.T) {
	volume := swaptest.WithCapturedTenantClaim(swaptest.AdoptedVolume("pvc-1"), "local-path")

	pv := BuildReplacement(volume, swaptest.SwapPool(pools.DefaultNodeIdentityKey))
	pv.Status.Phase = corev1.VolumeReleased

	if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Fatalf("this test is only meaningful against reclaimPolicy Delete, which is what "+
			"capture usually resolves to and the only policy Ours examines; got %q",
			pv.Spec.PersistentVolumeReclaimPolicy)
	}
	if !pv.DeletionTimestamp.IsZero() {
		t.Fatal("this test is only meaningful against a PV that is not already terminating")
	}

	if legacygc.Ours(pv) {
		t.Fatalf("legacygc.Ours claims the replacement PV: legacy GC would collect a LIVE CSI "+
			"volume, and what that admits it to ends in the node agent's release path "+
			"(internal/node/agent/release.go) doing os.RemoveAll on spec.path. "+
			"annotations = %v", pv.Annotations)
	}

	// THE CONTROL, and it is what stops the assertion above passing for
	// the wrong reason. If Ours returned false here too, the check above
	// would be measuring the phase or the policy rather than the value.
	collectable := pv.DeepCopy()
	collectable.Annotations[legacygc.AnnotationProvisionedBy] = legacygc.ProvisionerLocalPath
	if !legacygc.Ours(collectable) {
		t.Fatalf("the same PV with the LEGACY provisioner value is not collectable either, so "+
			"the assertion above proves nothing about the value: Ours is deciding on some "+
			"other conjunct. pv = %+v", collectable)
	}
}
