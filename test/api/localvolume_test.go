// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
)

func validVolume(name string) *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            "worker-07",
			PoolName:          "default",
			Path:              "/opt/local-volume/" + name,
			RequestedBytes:    10 << 30,
			OvercommitPercent: 100,
			QuotaMode:         v1alpha1.QuotaModeEnforce,
			Provenance:        v1alpha1.ProvenanceNative,
		},
	}
}

func TestVolumeAcceptsValidSpec(t *testing.T) {
	v := validVolume("accept-valid")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("valid volume rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })
}

func TestVolumeRejectsRelativePath(t *testing.T) {
	v := validVolume("reject-relative")
	v.Spec.Path = "relative/path"
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("relative path accepted; it must be absolute")
	}
}

func TestVolumeRejectsOvercommitBelow100(t *testing.T) {
	v := validVolume("reject-under-overcommit")
	v.Spec.OvercommitPercent = 50
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("overcommitPercent below 100 accepted; that would UNDER-provision, which has no meaning")
	}
}

func TestVolumeRejectsUnknownQuotaMode(t *testing.T) {
	v := validVolume("reject-bad-mode")
	v.Spec.QuotaMode = "Observe"
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("Observe accepted; it was deliberately removed from the design")
	}
}

func TestVolumeRejectsUnknownProvenance(t *testing.T) {
	v := validVolume("reject-bad-provenance")
	v.Spec.Provenance = "Migrated"
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("bogus provenance accepted; it must be constrained to the Native|Adopted enum")
	}
}

func TestVolumeRejectsZeroRequestedBytes(t *testing.T) {
	v := validVolume("reject-zero-requested")
	v.Spec.RequestedBytes = 0
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("requestedBytes=0 accepted; Minimum=1 should reject it")
	}
}

func TestVolumeRejectsEmptyNodeID(t *testing.T) {
	v := validVolume("reject-empty-nodeid")
	v.Spec.NodeID = ""
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("empty nodeID accepted; MinLength=1 should reject it")
	}
}

func TestVolumeRejectsEmptyPoolName(t *testing.T) {
	v := validVolume("reject-empty-poolname")
	v.Spec.PoolName = ""
	if err := k8sClient.Create(ctx, v); err == nil {
		t.Fatal("empty poolName accepted; MinLength=1 should reject it")
	}
}

// Regression coverage: validVolume sets OvercommitPercent, QuotaMode and
// Provenance explicitly in every other test in this file, so the whole
// suite would stay green even if all three +kubebuilder:default markers
// were deleted from LocalVolumeSpec. This test creates a volume that omits
// all three fields and asserts the documented defaults (100/Enforce/Native)
// actually materialize on the stored object.
func TestVolumeAppliesDefaults(t *testing.T) {
	v := &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "defaults-applied"},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:         "worker-07",
			PoolName:       "default",
			Path:           "/opt/local-volume/defaults-applied",
			RequestedBytes: 10 << 30,
		},
	}
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("volume with omitted defaults rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	if v.Spec.OvercommitPercent != 100 {
		t.Errorf("OvercommitPercent = %d, want 100", v.Spec.OvercommitPercent)
	}
	if v.Spec.QuotaMode != v1alpha1.QuotaModeEnforce {
		t.Errorf("QuotaMode = %q, want %q", v.Spec.QuotaMode, v1alpha1.QuotaModeEnforce)
	}
	if v.Spec.Provenance != v1alpha1.ProvenanceNative {
		t.Errorf("Provenance = %q, want %q", v.Spec.Provenance, v1alpha1.ProvenanceNative)
	}
}

// A volume cannot move between nodes — that would be a data move, which is
// explicitly out of scope.
func TestVolumeIdentityFieldsAreImmutable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*v1alpha1.LocalVolume)
	}{
		{"nodeID", func(v *v1alpha1.LocalVolume) { v.Spec.NodeID = "worker-99" }},
		{"poolName", func(v *v1alpha1.LocalVolume) { v.Spec.PoolName = "other" }},
		{"path", func(v *v1alpha1.LocalVolume) { v.Spec.Path = "/opt/local-volume/moved" }},

		// provenance joined this table later.
		// It is not an identity field in the same sense as the three
		// above -- nothing about it names a node or a disk -- but it is
		// immutable for a sharper reason: provenance is what the admission
		// guard against enforcing an adopted volume keys on, and an
		// admission guard can only ever see one update at a time.
		{"provenance", func(v *v1alpha1.LocalVolume) { v.Spec.Provenance = v1alpha1.ProvenanceAdopted }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Object names must be lowercase RFC 1123 subdomains; tc.name
			// ("nodeID", "poolName") is also used as the subtest label, so
			// it is lowercased only for the object name here.
			v := validVolume("immutable-" + strings.ToLower(tc.name))
			if err := k8sClient.Create(ctx, v); err != nil {
				t.Fatalf("create: %v", err)
			}
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

			tc.mutate(v)
			if err := k8sClient.Update(ctx, v); err == nil {
				t.Fatalf("%s mutated; it must be immutable", tc.name)
			}
		})
	}
}

// requestedBytes must remain mutable — expansion is a headline feature and
// works by changing exactly this field.
func TestVolumeRequestedBytesIsMutable(t *testing.T) {
	v := validVolume("mutable-size")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	v.Spec.RequestedBytes = 20 << 30
	if err := k8sClient.Update(ctx, v); err != nil {
		t.Fatalf("expansion must be allowed: %v", err)
	}
}

// Regression test for the CEL-bypass hole: `spec` was tagged
// `json:"spec,omitempty"`, so controller-gen emitted no root
// `required: [spec]`. That let a client strip spec to null via a merge
// patch, after which CEL transition rules (self == oldSelf) are skipped —
// they only run when oldSelf has the field — so a follow-up patch could set
// any value at all, including mutating fields the schema calls immutable.
func TestVolumeSpecStripThenMutateIsRejected(t *testing.T) {
	v := validVolume("strip-then-mutate")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	stripPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":null}`))
	if err := k8sClient.Patch(ctx, v.DeepCopy(), stripPatch); err == nil {
		t.Fatal("spec stripped to null via merge patch; spec must be a required root field")
	}

	// Belt and suspenders: even if the strip had somehow gone through, the
	// point of the exploit was the follow-up patch bypassing immutability.
	// Send it anyway and confirm the stored object never moves.
	mutatePatch := client.RawPatch(types.MergePatchType, []byte(
		`{"spec":{"nodeID":"worker-99","poolName":"default",`+
			`"path":"/opt/local-volume/strip-then-mutate","requestedBytes":10737418240}}`))
	_ = k8sClient.Patch(ctx, v.DeepCopy(), mutatePatch)

	var got v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(v), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.NodeID != "worker-07" {
		t.Errorf("nodeID = %q after strip-then-mutate sequence, want unchanged %q", got.Spec.NodeID, "worker-07")
	}
}

// A LocalVolume with no spec key at all must be rejected outright — the
// required-fields and absolute-path CEL rules inside spec never evaluate if
// spec itself is optional and absent. Uses an unstructured object because
// the typed client can never omit a non-pointer struct field: encoding/json
// always serializes it, even at its zero value.
func TestVolumeRejectsCreateWithNoSpec(t *testing.T) {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolume")
	u.SetName("reject-no-spec")

	err := k8sClient.Create(ctx, u)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
		t.Fatal("LocalVolume with no spec accepted; spec must be a required root field")
	}
}

func TestVolumeStatusIsASubresource(t *testing.T) {
	v := validVolume("status-subresource")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	v.Status.Phase = v1alpha1.VolumePhaseReady
	v.Status.ProjectID = 74213
	if err := k8sClient.Status().Update(ctx, v); err != nil {
		t.Fatalf("status update: %v", err)
	}

	var got v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(v), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.ProjectID != 74213 {
		t.Errorf("projectID = %d, want 74213", got.Status.ProjectID)
	}
}

// A structural CRD schema prunes fields it does not declare, so a status
// written with inodeLimit set comes back zeroed if config/crd was not
// regenerated. That makes this a test of the manifest as much as of the
// Go type.
func TestLocalVolumeStatusCarriesInodeLimit(t *testing.T) {
	lv := validVolume("lv-inode-limit")
	if err := k8sClient.Create(ctx, lv); err != nil {
		t.Fatalf("creating: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, lv) })

	lv.Status.InodeLimit = 2621440
	lv.Status.AppliedInodeLimit = 0 // Account mode: nothing applied.
	if err := k8sClient.Status().Update(ctx, lv); err != nil {
		t.Fatalf("updating status: %v", err)
	}

	var got v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(lv), &got); err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if got.Status.InodeLimit != 2621440 {
		t.Fatalf("status.inodeLimit = %d, want 2621440 "+
			"(zero means the CRD lacks the field; run make manifests)", got.Status.InodeLimit)
	}
	if got.Status.AppliedInodeLimit != 0 {
		t.Fatalf("status.appliedInodeLimit = %d, want 0", got.Status.AppliedInodeLimit)
	}
}

// The claim is what makes a.meta descriptor forensically useful: without
// it a recovery reading the pool root knows a volume existed but not who
// owned it. It is supplied by CreateVolume, which is the
// first thing that knows it.
func TestLocalVolumeAcceptsAClaim(t *testing.T) {
	volume := validVolume("claimed")
	volume.Spec.Claim = &v1alpha1.ClaimRef{
		Namespace: "prod",
		Name:      "data-postgres-0",
		UID:       "8f2c1b9e-0000-0000-0000-000000000000",
	}
	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating a volume with a claim: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })

	var got v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(volume), &got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Claim == nil {
		t.Fatal("spec.claim round-tripped as nil; the CRD dropped it")
	}
	if got.Spec.Claim.Namespace != "prod" || got.Spec.Claim.Name != "data-postgres-0" {
		t.Fatalf("spec.claim = %+v, want prod/data-postgres-0", got.Spec.Claim)
	}
	// UID is carried on the API object even though the descriptor drops
	// it: status.formerClaim needs it to tell two PVCs that
	// shared a name apart.
	if got.Spec.Claim.UID == "" {
		t.Fatal("spec.claim.uid was dropped; formerClaim needs it")
	}
}

// A claim naming a name but no namespace is not a claim. ClaimRef makes
// both required, and this pins that the CRD schema says so rather than
// only the Go type.
func TestLocalVolumeRejectsAClaimWithoutANamespace(t *testing.T) {
	volume := validVolume("claim-no-namespace")
	volume.Spec.Claim = &v1alpha1.ClaimRef{Name: "data-postgres-0"}
	if err := k8sClient.Create(ctx, volume); err == nil {
		_ = k8sClient.Delete(ctx, volume)
		t.Fatal("a claim with no namespace was accepted")
	}
}

// Zero means "use the pool's resolution", so it must be a legal value —
// and negative must not be, or a status patch could hand the node a
// nonsense ratio.
func TestLocalVolumeInodeLimitPerGiBBounds(t *testing.T) {
	accepted := validVolume("inode-ratio-zero")
	accepted.Spec.InodeLimitPerGiB = 0
	if err := k8sClient.Create(ctx, accepted); err != nil {
		t.Fatalf("inodeLimitPerGiB=0 must be legal: it means derive from the pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, accepted) })

	explicit := validVolume("inode-ratio-explicit")
	explicit.Spec.InodeLimitPerGiB = 65536
	if err := k8sClient.Create(ctx, explicit); err != nil {
		t.Fatalf("an explicit inodeLimitPerGiB was rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, explicit) })

	negative := validVolume("inode-ratio-negative")
	negative.Spec.InodeLimitPerGiB = -1
	if err := k8sClient.Create(ctx, negative); err == nil {
		_ = k8sClient.Delete(ctx, negative)
		t.Fatal("inodeLimitPerGiB=-1 was accepted; Minimum=0 is missing from the CRD")
	}
}

// Regression test: status.projectID is a uint32 with no schema-level lower
// bound, so controller-gen emits `format: int32` with no `minimum`. A status
// patch setting it to -1 was accepted, after which every LocalVolume in the
// cluster became undecodable by the typed client (json: cannot unmarshal
// number -1...
func TestVolumeStatusRejectsNegativeProjectID(t *testing.T) {
	v := validVolume("reject-negative-projectid")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	// Patched via an unstructured object rather than v.DeepCopy(): the typed
	// client decodes the server's response body back into LocalVolumeStatus,
	// and a uint32 field cannot represent -1, so Patch would return a
	// client-side JSON decode error even if the apiserver had ACCEPTED the
	// write — that confound would make this test pass whether or not the
	// schema actually rejects negative values. Using an unstructured
	// object sidesteps client-side decoding entirely, so a non-nil error
	// here can only mean the apiserver itself rejected the patch.
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolume")
	u.SetName(v.Name)
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"projectID":-1}}`))
	if err := k8sClient.Status().Patch(ctx, u, patch); err == nil {
		t.Fatal("negative projectID accepted; it must be rejected before it poisons LIST/GET for the whole kind")
	}
}

// stampCursor's MaxLength=4096 is PATH_MAX. Without it the field is
// unbounded in the schema, and a status write is a route to large objects
// in etcd. The two subtests share one volume and update in sequence: exactly
// at the boundary must be accepted, one character past it must be rejected.
func TestVolumeStatusStampCursorMaxLength(t *testing.T) {
	v := validVolume("stamp-cursor-maxlength")
	if err := k8sClient.Create(ctx, v); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, v) })

	t.Run("4096 accepted", func(t *testing.T) {
		v.Status.StampCursor = strings.Repeat("a", 4096)
		if err := k8sClient.Status().Update(ctx, v); err != nil {
			t.Fatalf("a 4096-character stampCursor (PATH_MAX) was rejected: %v", err)
		}
	})

	t.Run("4097 rejected", func(t *testing.T) {
		v.Status.StampCursor = strings.Repeat("a", 4097)
		if err := k8sClient.Status().Update(ctx, v); err == nil {
			t.Fatal("a 4097-character stampCursor was accepted; MaxLength=4096 should reject it")
		}
	})
}

// TestLegacyCleanupIsPresentInTheStoredObject proves the marker exists in
// etcd at its zero value, which is the precondition the CEL rule below
// needs in order to have a self to compare.
func TestLegacyCleanupIsPresentInTheStoredObject(t *testing.T) {
	volume := validVolume("legacycleanup-default")
	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating the volume: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })

	var raw unstructured.Unstructured
	raw.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("LocalVolume"))
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &raw); err != nil {
		t.Fatalf("reading the volume back unstructured: %v", err)
	}
	got, found, err := unstructured.NestedBool(raw.Object, "spec", "legacyCleanup")
	if err != nil {
		t.Fatalf("reading spec.legacyCleanup: %v", err)
	}
	if !found {
		t.Fatal("spec.legacyCleanup is ABSENT from the stored object. The CEL immutability " +
			"rule compares self to oldSelf and cannot see a field that is not there -- this " +
			"is the omitempty trap this type has been bitten by before")
	}
	if got {
		t.Errorf("spec.legacyCleanup = true on a volume that never set it")
	}
}

// TestLegacyCleanupIsImmutable is the one that must be measured rather
// than assumed. It asserts the transition rule actually fires on a real
// apiserver, in the direction that matters: false -> true on a live
// volume is an operator disarming the agent for that volume.
func TestLegacyCleanupIsImmutable(t *testing.T) {
	volume := validVolume("legacycleanup-immutable")
	if err := k8sClient.Create(ctx, volume); err != nil {
		t.Fatalf("creating the volume: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, volume) })

	var got v1alpha1.LocalVolume
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: volume.Name}, &got); err != nil {
		t.Fatalf("reading the volume back: %v", err)
	}
	got.Spec.LegacyCleanup = true
	err := k8sClient.Update(ctx, &got)
	if err == nil {
		t.Fatal("the apiserver ACCEPTED flipping spec.legacyCleanup false -> true on an " +
			"existing volume. The CEL rule is inert: check that the json tag has no " +
			"omitempty and that the marker survived controller-gen into the CRD")
	}
	if !strings.Contains(err.Error(), "legacyCleanup is immutable") {
		t.Errorf("rejected, but not by our rule -- got %v", err)
	}
}
