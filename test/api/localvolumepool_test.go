// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/uubk/local-volume-csi/api/v1alpha1"
)

func validPool(name string) *v1alpha1.LocalVolumePool {
	return &v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:                             "/opt/local-volume",
			NodeIdentityKey:                  "kubernetes.io/hostname",
			DefaultQuotaMode:                 v1alpha1.QuotaModeEnforce,
			MaxOvercommitPercent:             100,
			InodeLimitPerGiB:                 262144,
			MinInodesPerVolume:               8192,
			MaxInodeLimitPerGiB:              262144,
			InodeOversubscriptionWarnPercent: 100,
			ProjectIDRange:                   v1alpha1.ProjectIDRange{Start: 70000, End: 99999},
			Exhaustion: &v1alpha1.ExhaustionPolicy{
				OutOfSpacePolicy:        v1alpha1.OutOfSpaceDisabled,
				HighWaterPercent:        95,
				LowWaterPercent:         85,
				MinTaintDurationSeconds: 300,
			},
		},
	}
}

func TestPoolAcceptsValidSpec(t *testing.T) {
	p := validPool("accept-valid")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("valid pool rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })
}

func TestPoolRejectsRelativePath(t *testing.T) {
	p := validPool("reject-relative-path")
	p.Spec.Path = "opt/local-volume"
	err := k8sClient.Create(ctx, p)
	if err == nil {
		t.Fatal("relative path accepted; it must be absolute")
	}
	if !strings.Contains(err.Error(), "absolute") {
		t.Errorf("error should explain the path must be absolute, got: %v", err)
	}
}

// lowWater must sit below highWater or the hysteresis in the exhaustion
// policy is meaningless — the taint would apply and clear on the same
// reading.
func TestPoolRejectsInvertedWaterMarks(t *testing.T) {
	p := validPool("reject-inverted-water")
	p.Spec.Exhaustion.HighWaterPercent = 80
	p.Spec.Exhaustion.LowWaterPercent = 90
	if err := k8sClient.Create(ctx, p); err == nil {
		t.Fatal("lowWater >= highWater accepted")
	}
}

// The exhaustion block is optional: an admin may omit it entirely to accept
// all its field defaults. Because Exhaustion is a pointer, an omitted block
// is genuinely absent from the submitted object, so the type-level water-mark
// CEL rule (self.lowWaterPercent < self.highWaterPercent) must not evaluate
// against a synthesized zero-value struct — 0 < 0 is false, which would
// reject an otherwise-valid pool that never mentioned exhaustion at all.
func TestPoolAcceptsOmittedExhaustion(t *testing.T) {
	p := validPool("accept-omitted-exhaustion")
	p.Spec.Exhaustion = nil
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("pool with omitted exhaustion block rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Exhaustion == nil {
		t.Fatal("Spec.Exhaustion is nil after create; the {} default did not materialize")
	}
	assertDefaultExhaustion(t, *p.Spec.Exhaustion)
}

// assertDefaultExhaustion checks all six fields of the documented default
// exhaustion policy: OutOfSpacePolicy=Disabled, HighWaterPercent=95,
// LowWaterPercent=85, MinTaintDurationSeconds=300,
// VolumeEventThresholdsPercent={75,90,95,100},
// PoolEventThresholdsPercent={75,90,95}.
func assertDefaultExhaustion(t *testing.T, got v1alpha1.ExhaustionPolicy) {
	t.Helper()
	want := v1alpha1.ExhaustionPolicy{
		OutOfSpacePolicy:             v1alpha1.OutOfSpaceDisabled,
		HighWaterPercent:             95,
		LowWaterPercent:              85,
		MinTaintDurationSeconds:      300,
		VolumeEventThresholdsPercent: []int32{75, 90, 95, 100},
		PoolEventThresholdsPercent:   []int32{75, 90, 95},
	}
	if got.OutOfSpacePolicy != want.OutOfSpacePolicy {
		t.Errorf("OutOfSpacePolicy = %q, want %q", got.OutOfSpacePolicy, want.OutOfSpacePolicy)
	}
	if got.HighWaterPercent != want.HighWaterPercent {
		t.Errorf("HighWaterPercent = %d, want %d", got.HighWaterPercent, want.HighWaterPercent)
	}
	if got.LowWaterPercent != want.LowWaterPercent {
		t.Errorf("LowWaterPercent = %d, want %d", got.LowWaterPercent, want.LowWaterPercent)
	}
	if got.MinTaintDurationSeconds != want.MinTaintDurationSeconds {
		t.Errorf("MinTaintDurationSeconds = %d, want %d", got.MinTaintDurationSeconds, want.MinTaintDurationSeconds)
	}
	if !slices.Equal(got.VolumeEventThresholdsPercent, want.VolumeEventThresholdsPercent) {
		t.Errorf("VolumeEventThresholdsPercent = %v, want %v", got.VolumeEventThresholdsPercent, want.VolumeEventThresholdsPercent)
	}
	if !slices.Equal(got.PoolEventThresholdsPercent, want.PoolEventThresholdsPercent) {
		t.Errorf("PoolEventThresholdsPercent = %v, want %v", got.PoolEventThresholdsPercent, want.PoolEventThresholdsPercent)
	}
}

// Nothing else cross-checks the outer literal default (used when the
// exhaustion block is omitted entirely) against the inner per-field
// defaults (used when exhaustion is sent as an explicit {}). The two are
// maintained by hand in localvolumepool_types.go and must agree, or which
// path a caller happened to take would silently change the result.
func TestPoolExplicitEmptyExhaustionMatchesOmitted(t *testing.T) {
	p := validPool("explicit-empty-exhaustion")
	p.Spec.Exhaustion = &v1alpha1.ExhaustionPolicy{}
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("pool with explicit empty exhaustion block rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Exhaustion == nil {
		t.Fatal("Spec.Exhaustion is nil after create")
	}
	assertDefaultExhaustion(t, *p.Spec.Exhaustion)
}

// An explicit ratio above maxInodeLimitPerGiB is still rejected: the clamp
// exists to bound StorageClass overrides, and a clamp below the pool's own
// ratio is inoperative. Only the derive sentinel (0) is exempt.
func TestPoolRejectsMaxInodeLimitBelowExplicitRatio(t *testing.T) {
	p := validPool("reject-inode-clamp")
	p.Spec.InodeLimitPerGiB = 500000
	p.Spec.MaxInodeLimitPerGiB = 262144
	err := k8sClient.Create(ctx, p)
	if err == nil {
		t.Fatal("maxInodeLimitPerGiB below inodeLimitPerGiB accepted; the clamp would be inoperative")
	}
	if !strings.Contains(err.Error(), "clamp is inoperative") {
		t.Errorf("create rejected for a reason unrelated to the clamp: %v", err)
	}
}

func TestPoolRejectsInvertedProjectIDRange(t *testing.T) {
	p := validPool("reject-inverted-projid")
	p.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 99999, End: 70000}
	if err := k8sClient.Create(ctx, p); err == nil {
		t.Fatal("projectIDRange with start > end accepted")
	}
}

// Path and identity key are immutable because existing volumes resolved their
// own nodeID and path against them. Changing either re-keys or relocates every
// volume in the pool at once.
func TestPoolPathIsImmutable(t *testing.T) {
	p := validPool("immutable-path")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	p.Spec.Path = "/opt/somewhere-else"
	if err := k8sClient.Update(ctx, p); err == nil {
		t.Fatal("path mutated; it must be immutable")
	}
}

func TestPoolNodeIdentityKeyIsImmutable(t *testing.T) {
	p := validPool("immutable-identity")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	p.Spec.NodeIdentityKey = "topology.kubernetes.io/zone"
	if err := k8sClient.Update(ctx, p); err == nil {
		t.Fatal("nodeIdentityKey mutated; it must be immutable")
	}
}

// The range may grow but never shrink: a narrowed range could exclude project
// IDs already stamped on disk.
func TestPoolProjectIDRangeMayOnlyWiden(t *testing.T) {
	p := validPool("projid-widen")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	widened := p.DeepCopy()
	widened.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 60000, End: 99999}
	if err := k8sClient.Update(ctx, widened); err != nil {
		t.Errorf("widening the range should be allowed: %v", err)
	}

	narrowed := widened.DeepCopy()
	narrowed.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 80000, End: 90000}
	if err := k8sClient.Update(ctx, narrowed); err == nil {
		t.Error("narrowing the range accepted; already-allocated IDs could fall outside it")
	}
}

// Regression test for the CEL-bypass hole: `spec` was tagged
// `json:"spec,omitempty"`, so controller-gen emitted no root
// `required: [spec]`. That let a client strip spec to null via a merge
// patch, after which CEL transition rules (self == oldSelf, and the
// widen-only projectIDRange rule) are skipped — they only run when oldSelf
// has the field.
func TestPoolSpecStripThenMutateIsRejected(t *testing.T) {
	p := validPool("strip-then-mutate")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	stripPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":null}`))
	if err := k8sClient.Patch(ctx, p.DeepCopy(), stripPatch); err == nil {
		t.Fatal("spec stripped to null via merge patch; spec must be a required root field")
	}

	// Belt and suspenders: even if the strip had somehow gone through, the
	// point of the exploit was the follow-up patch bypassing immutability
	// and the widen-only rule. Send it anyway and confirm the stored object
	// never moves.
	mutatePatch := client.RawPatch(types.MergePatchType, []byte(
		`{"spec":{"path":"/elsewhere","nodeIdentityKey":"kubernetes.io/hostname",`+
			`"defaultQuotaMode":"Enforce","maxOvercommitPercent":100,`+
			`"inodeLimitPerGiB":262144,"minInodesPerVolume":8192,`+
			`"maxInodeLimitPerGiB":262144,"inodeOversubscriptionWarnPercent":100,`+
			`"projectIDRange":{"start":80000,"end":90000}}}`))
	_ = k8sClient.Patch(ctx, p.DeepCopy(), mutatePatch)

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Path != "/opt/local-volume" {
		t.Errorf("path = %q after strip-then-mutate sequence, want unchanged %q", got.Spec.Path, "/opt/local-volume")
	}
	want := v1alpha1.ProjectIDRange{Start: 70000, End: 99999}
	if got.Spec.ProjectIDRange != want {
		t.Errorf("projectIDRange = %+v after strip-then-mutate sequence, want unchanged %+v", got.Spec.ProjectIDRange, want)
	}
}

// A LocalVolumePool with no spec key at all must be rejected outright — the
// required-fields and absolute-path CEL rules inside spec never evaluate if
// spec itself is optional and absent. Uses an unstructured object because
// the typed client can never omit a non-pointer struct field: encoding/json
// always serializes it, even at its zero value.
func TestPoolRejectsCreateWithNoSpec(t *testing.T) {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolumePool")
	u.SetName("reject-no-spec")

	err := k8sClient.Create(ctx, u)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
		t.Fatal("LocalVolumePool with no spec accepted; spec must be a required root field")
	}
}

// A cluster-scoped kind must not accept a namespace. The apiserver may prove
// this one of two ways: reject the request outright because a namespace was
// set on a cluster-scoped resource, or accept it and clear the namespace.
func TestPoolIsClusterScoped(t *testing.T) {
	p := validPool("cluster-scoped")
	p.Namespace = "default"
	err := k8sClient.Create(ctx, p)
	if err != nil {
		// Rejected outright: the server refused a namespace on a
		// cluster-scoped resource. That proves the property too — but only
		// if the rejection is actually ABOUT the namespace.
		if !strings.Contains(strings.ToLower(err.Error()), "namespace") {
			t.Fatalf("create rejected for a reason unrelated to namespacing/scope: %v", err)
		}
		return
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Namespace != "" {
		t.Errorf("namespace = %q; a cluster-scoped object must not retain one", p.Namespace)
	}
}

// A pool that omits inodeLimitPerGiB must persist 0, not 262144. Zero is
// the sentinel that means "derive from the filesystem"; a
// defaulted 262144 would silently reinstate the constant this change
// exists to remove.
func TestPoolInodeLimitPerGiBDefaultsToDeriveSentinel(t *testing.T) {
	pool := validPool("inode-derive-default")
	pool.Spec.InodeLimitPerGiB = 0

	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pool), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.InodeLimitPerGiB != 0 {
		t.Errorf("inodeLimitPerGiB = %d, want 0 (the derive sentinel); "+
			"a non-zero value means a CRD default is still being applied",
			got.Spec.InodeLimitPerGiB)
	}
}

// The clamp rule must NOT bite when the ratio is derived — the node clamps
// the derived value against maxInodeLimitPerGiB itself.
func TestPoolAcceptsLowMaxInodeLimitWhenRatioIsDerived(t *testing.T) {
	pool := validPool("inode-clamp-derived")
	pool.Spec.InodeLimitPerGiB = 0
	pool.Spec.MaxInodeLimitPerGiB = 1024

	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("create rejected a derived ratio with a low clamp, want accepted: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })
}

// Project-ID range exhaustion, caught at admission rather than at runtime.
// The configured range is an implicit per-filesystem volume cap, so a
// range narrower than the cap it is meant to serve is a misconfiguration
// that must not be discovered when the last ID is handed out.
func TestPoolRejectsAProjectIDRangeNarrowerThanMaxVolumesPerNode(t *testing.T) {
	p := validPool("reject-narrow-range")
	p.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 70000, End: 70009} // 10 IDs
	p.Spec.MaxVolumesPerNode = 11
	err := k8sClient.Create(ctx, p)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })
		t.Fatal("a 10-ID range was accepted for maxVolumesPerNode 11")
	}
	if !strings.Contains(err.Error(), "maxVolumesPerNode") {
		t.Errorf("error should name maxVolumesPerNode, got: %v", err)
	}
}

// The boundary in the accepting direction. A range of exactly N IDs must
// serve a cap of exactly N -- an off-by-one here rejects the precisely
// correct configuration, which is the worst kind of admission bug because
// the operator did the arithmetic right.
func TestPoolAcceptsAProjectIDRangeExactlyAsWideAsMaxVolumesPerNode(t *testing.T) {
	p := validPool("accept-exact-range")
	p.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 70000, End: 70009} // 10 IDs
	p.Spec.MaxVolumesPerNode = 10
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("a 10-ID range was rejected for maxVolumesPerNode 10: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })
}

// unstructuredPoolWithMaxVolumesPerNode builds a LocalVolumePool as raw
// unstructured content with maxVolumesPerNode set to a literal value on the
// wire. That is something the typed client cannot do for this field at its
// zero value: MaxVolumesPerNode is a plain int32 tagged
// `json:"maxVolumesPerNode,omitempty"`, and encoding/json drops an omitempty
// scalar at its zero value unconditionally -- there is no way for a typed
// client to distinguish "left untouched" from "explicitly assigned 0" for a
// bare int field, so both would produce byte-identical JSON with no
// maxVolumesPerNode key at all.
func unstructuredPoolWithMaxVolumesPerNode(name string, maxVolumesPerNode int64, start, end uint32) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolumePool")
	u.SetName(name)
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(unstructured.SetNestedField(u.Object, "/opt/local-volume", "spec", "path"))
	must(unstructured.SetNestedField(u.Object, int64(start), "spec", "projectIDRange", "start"))
	must(unstructured.SetNestedField(u.Object, int64(end), "spec", "projectIDRange", "end"))
	must(unstructured.SetNestedField(u.Object, maxVolumesPerNode, "spec", "maxVolumesPerNode"))
	return u
}

// maxVolumesPerNode is optional and zero means unbounded, so
// neither an omitted field nor an explicit zero may be measured against
// the range. The two subtests exercise genuinely different requests:
// "omitted" never puts maxVolumesPerNode on the wire at all, and "explicit
// zero" puts a literal 0 there -- a real shape, since an operator can write
// `maxVolumesPerNode: 0` in a raw manifest to say "unbounded" explicitly.
func TestPoolAcceptsAnyRangeWhenMaxVolumesPerNodeIsUnbounded(t *testing.T) {
	t.Run("omitted", func(t *testing.T) {
		p := validPool("accept-unbounded-omitted")
		p.Spec.ProjectIDRange = v1alpha1.ProjectIDRange{Start: 70000, End: 70000} // 1 ID
		if err := k8sClient.Create(ctx, p); err != nil {
			t.Fatalf("a 1-ID range was rejected with maxVolumesPerNode omitted: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })
	})

	t.Run("explicit zero", func(t *testing.T) {
		u := unstructuredPoolWithMaxVolumesPerNode("accept-unbounded-explicit-zero", 0, 70000, 70000) // 1 ID
		if err := k8sClient.Create(ctx, u); err != nil {
			t.Fatalf("a 1-ID range was rejected with a literal maxVolumesPerNode: 0 on the wire: %v", err)
		}
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
	})
}

// Companion to the "explicit zero" subtest above, and the proof that the
// unstructured wire path actually reaches the apiserver rather than being
// silently dropped the same way the typed client drops it. A NON-zero
// maxVolumesPerNode sent the same unstructured way, paired with a range one
// ID too narrow for it, must still be rejected.
func TestPoolRejectsALiteralMaxVolumesPerNodeTooNarrowForTheRange(t *testing.T) {
	u := unstructuredPoolWithMaxVolumesPerNode("reject-literal-narrow", 2, 70000, 70000) // 1 ID, cap 2
	err := k8sClient.Create(ctx, u)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
		t.Fatal("a 1-ID range was accepted for a literal maxVolumesPerNode: 2 sent via unstructured content")
	}
	if !strings.Contains(err.Error(), "maxVolumesPerNode") {
		t.Errorf("error should name maxVolumesPerNode, got: %v", err)
	}
}

// Adoption mirrors Exhaustion's pointer discipline: a pool that never
// mentions it must come back with Spec.Adoption == nil, NOT a synthesized
// zero-valued struct. This is what pins the nil-means-default rule -- the node
// resolves a nil Adoption to the default throttle in Go, and getting this
// backwards would turn every pool that never mentions adoption into an
// unthrottled one.
func TestPoolAcceptsOmittedAdoption(t *testing.T) {
	p := validPool("accept-omitted-adoption")
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("pool with omitted adoption block rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Adoption != nil {
		t.Fatalf("Spec.Adoption = %+v after create, want nil; a pointer field must not be "+
			"defaulted into a synthesized struct", p.Spec.Adoption)
	}
}

// An explicit, empty adoption block is a different request from an omitted
// one (see TestPoolAcceptsOmittedAdoption above) and gets the field-level
// default: stampInodesPerSecond must materialize as 1000.
func TestPoolAcceptsEmptyAdoptionDefaultsStampRate(t *testing.T) {
	p := validPool("accept-empty-adoption")
	p.Spec.Adoption = &v1alpha1.AdoptionPolicy{}
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("pool with an explicit empty adoption block rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Adoption == nil {
		t.Fatal("Spec.Adoption is nil after create; the {} default did not materialize")
	}
	if p.Spec.Adoption.StampInodesPerSecond != 1000 {
		t.Errorf("stampInodesPerSecond = %d, want 1000", p.Spec.Adoption.StampInodesPerSecond)
	}
}

// unstructuredPoolWithStampInodesPerSecond builds a LocalVolumePool with a
// literal spec.adoption.stampInodesPerSecond on the wire, the same way
// unstructuredPoolWithMaxVolumesPerNode does above and for the identical
// reason: StampInodesPerSecond is a plain int32 tagged
// `json:"stampInodesPerSecond,omitempty"`, so the typed client can never
// distinguish "omitted" from "explicitly 0" for it -- both
// &AdoptionPolicy{} and &AdoptionPolicy{StampInodesPerSecond: 0} marshal to
// byte-identical JSON (`"adoption":{}`). Building the object as unstructured
// content sidesteps struct marshaling entirely: a map entry is emitted
// regardless of its value.
func unstructuredPoolWithStampInodesPerSecond(name string, stampInodesPerSecond int64, start, end uint32) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolumePool")
	u.SetName(name)
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(unstructured.SetNestedField(u.Object, "/opt/local-volume", "spec", "path"))
	must(unstructured.SetNestedField(u.Object, int64(start), "spec", "projectIDRange", "start"))
	must(unstructured.SetNestedField(u.Object, int64(end), "spec", "projectIDRange", "end"))
	must(unstructured.SetNestedField(u.Object, stampInodesPerSecond, "spec", "adoption", "stampInodesPerSecond"))
	return u
}

// An explicit stampInodesPerSecond: 0 is a legal choice -- unthrottled --
// and must be PRESERVED across the round trip, not re-defaulted to 1000.
// This is exactly the shape (a +kubebuilder:default field with omitempty,
// sent as an explicit zero rather than an explicit {}) that once let a JSON
// tag silently defeat every CEL immutability rule in this repo: if the
// apiserver re-applies the default here, an operator's explicit
// "unthrottled" choice is silently overwritten.
func TestPoolAcceptsExplicitZeroStampRatePreservedNotRedefaulted(t *testing.T) {
	u := unstructuredPoolWithStampInodesPerSecond("accept-zero-stamp-rate", 0, 70000, 99999)
	if err := k8sClient.Create(ctx, u); err != nil {
		t.Fatalf("pool with a literal stampInodesPerSecond: 0 on the wire rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(u), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Adoption == nil {
		t.Fatal("Spec.Adoption is nil after create; the explicit adoption block was dropped")
	}
	if got.Spec.Adoption.StampInodesPerSecond != 0 {
		t.Errorf("stampInodesPerSecond = %d after an explicit 0 on the wire, want 0 "+
			"(unthrottled is a legal explicit choice, not a value to re-default)",
			got.Spec.Adoption.StampInodesPerSecond)
	}
}

// An explicit, empty adoption block gets stampBudgetSeconds' field-level
// default too, alongside stampInodesPerSecond's -- the same distinction
// TestPoolAcceptsOmittedAdoption and this test draw for the rate applies
// unchanged to the budget: an omitted block stays nil, while a present,
// empty one gets every field's default.
func TestPoolAcceptsEmptyAdoptionDefaultsStampBudget(t *testing.T) {
	p := validPool("accept-empty-adoption-budget")
	p.Spec.Adoption = &v1alpha1.AdoptionPolicy{}
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("pool with an explicit empty adoption block rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Adoption == nil {
		t.Fatal("Spec.Adoption is nil after create; the {} default did not materialize")
	}
	if p.Spec.Adoption.StampBudgetSeconds != 5 {
		t.Errorf("stampBudgetSeconds = %d, want 5", p.Spec.Adoption.StampBudgetSeconds)
	}
}

// unstructuredPoolWithStampBudgetSeconds mirrors
// unstructuredPoolWithStampInodesPerSecond above and exists for the same
// reason: StampBudgetSeconds is `json:"stampBudgetSeconds,omitempty"`, so
// the typed client can never put a literal 0 on the wire -- omitempty
// drops it, and the apiserver would see an omitted field and default it
// to 5 rather than ever evaluating Minimum=1 against a 0 it never
// receives. Only unstructured content can prove the rejection.
func unstructuredPoolWithStampBudgetSeconds(name string, stampBudgetSeconds int64, start, end uint32) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(v1alpha1.GroupVersion.String())
	u.SetKind("LocalVolumePool")
	u.SetName(name)
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(unstructured.SetNestedField(u.Object, "/opt/local-volume", "spec", "path"))
	must(unstructured.SetNestedField(u.Object, int64(start), "spec", "projectIDRange", "start"))
	must(unstructured.SetNestedField(u.Object, int64(end), "spec", "projectIDRange", "end"))
	must(unstructured.SetNestedField(u.Object, stampBudgetSeconds, "spec", "adoption", "stampBudgetSeconds"))
	return u
}

// stampBudgetSeconds: 0 is not a legal choice the way stampInodesPerSecond's
// 0 is -- a zero budget is a context that is already expired, so no slice
// could ever stamp an entry and every adopted volume on the pool would
// stall permanently. Minimum=1 must reject it outright rather than
// silently keeping it or re-defaulting it.
func TestPoolRejectsZeroStampBudgetSeconds(t *testing.T) {
	u := unstructuredPoolWithStampBudgetSeconds("reject-zero-stamp-budget", 0, 70100, 99999)
	if err := k8sClient.Create(ctx, u); err == nil {
		t.Fatal("pool with a literal stampBudgetSeconds: 0 on the wire accepted; " +
			"Minimum=1 should reject it")
	}
}

// stampBudgetSeconds: 31 is one past the ceiling and must be rejected.
// The ceiling is 30, not 60: internal/node/agent's DefaultResyncPeriod and
// internal/controller/csi's DefaultProvisionTimeout are both 60s, but 60 is
// not a safe ceiling to
// match -- it is the FIRST value that reliably exhausts that backstop,
// since waitForReady's clock starts when CreateVolume arrives and a
// concurrently arriving native volume's own reconcile cannot even start
// until this pool's single worker finishes the slice already running.
func TestPoolRejectsStampBudgetSecondsAboveMaximum(t *testing.T) {
	p := validPool("reject-stamp-budget-too-high")
	p.Spec.Adoption = &v1alpha1.AdoptionPolicy{StampBudgetSeconds: 31}
	if err := k8sClient.Create(ctx, p); err == nil {
		t.Fatal("stampBudgetSeconds: 31 accepted; Maximum=30 should reject it")
	}
}

// TestPoolAcceptsStampBudgetSecondsAtMaximum is the boundary companion to
// TestPoolRejectsStampBudgetSecondsAboveMaximum: 30 itself must still be
// a legal, explicit choice.
func TestPoolAcceptsStampBudgetSecondsAtMaximum(t *testing.T) {
	p := validPool("accept-stamp-budget-at-maximum")
	p.Spec.Adoption = &v1alpha1.AdoptionPolicy{StampBudgetSeconds: 30}
	if err := k8sClient.Create(ctx, p); err != nil {
		t.Fatalf("stampBudgetSeconds: 30 rejected: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, p) })

	if p.Spec.Adoption.StampBudgetSeconds != 30 {
		t.Errorf("stampBudgetSeconds = %d, want 30", p.Spec.Adoption.StampBudgetSeconds)
	}
}

// TestLegacyGCPolicyDefaultsToRetain proves the default is applied by the
// APISERVER, not merely declared in Go. A pool created without the field
// must read back Retain -- the whole opt-in guarantee rests
// on this, and a default that silently failed to apply would read as
// empty string, which the reconciler's switch treats as "not Delete" and
// so would still behave correctly.
func TestLegacyGCPolicyDefaultsToRetain(t *testing.T) {
	pool := validPool("legacygc-default")
	pool.Spec.LegacyGCPolicy = ""
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("creating the pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool.Name}, &got); err != nil {
		t.Fatalf("reading the pool back: %v", err)
	}
	if got.Spec.LegacyGCPolicy != v1alpha1.LegacyGCRetain {
		t.Errorf("legacyGCPolicy = %q, want %q; the apiserver did not apply the default, "+
			"so a pool an operator never configured is not provably opted OUT of legacy "+
			"GC's recursive delete", got.Spec.LegacyGCPolicy, v1alpha1.LegacyGCRetain)
	}
}

// TestLegacyGCPolicyRejectsAnUnknownValue pins the enum. Without it a
// typo would be stored verbatim, the reconciler's switch would read it as
// "not Delete", and an operator who meant Delete would get silence.
func TestLegacyGCPolicyRejectsAnUnknownValue(t *testing.T) {
	pool := validPool("legacygc-badvalue")
	pool.Spec.LegacyGCPolicy = v1alpha1.LegacyGCPolicy("delete")
	err := k8sClient.Create(ctx, pool)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		t.Fatal("the apiserver accepted legacyGCPolicy \"delete\"; the enum is lowercase-" +
			"sensitive and a typo must be refused rather than read as Retain")
	}
	if !strings.Contains(err.Error(), "legacyGCPolicy") {
		t.Errorf("rejection did not name the field: %v", err)
	}
}

// TestLegacyGCPolicyAcceptsDelete is the acceptance half. The design
// asks for acceptance AND rejection on both new fields, and a suite that
// only ever proves things are REFUSED would stay green against a CRD that
// refuses everything.
func TestLegacyGCPolicyAcceptsDelete(t *testing.T) {
	pool := validPool("legacygc-accepts-delete")
	pool.Spec.LegacyGCPolicy = v1alpha1.LegacyGCDelete
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("the apiserver REFUSED the one value that turns collection on: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool.Name}, &got); err != nil {
		t.Fatalf("reading the pool back: %v", err)
	}
	if got.Spec.LegacyGCPolicy != v1alpha1.LegacyGCDelete {
		t.Errorf("legacyGCPolicy = %q, want Delete; the value did not round-trip",
			got.Spec.LegacyGCPolicy)
	}
}

// TestOrphanPolicyDefaultsToRetain proves the default is applied by the
// APISERVER, not merely declared in Go -- the same argument
// TestLegacyGCPolicyDefaultsToRetain makes, with the same reason to
// assert the exact value: the reaper's policy switch treats anything
// that is not Delete as Retain, so a default that silently failed to
// apply would still behave safely and a test asserting the safe
// behaviour would pass on a broken default.
func TestOrphanPolicyDefaultsToRetain(t *testing.T) {
	pool := validPool("orphan-default")
	pool.Spec.OrphanPolicy = ""
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("creating the pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool.Name}, &got); err != nil {
		t.Fatalf("reading the pool back: %v", err)
	}
	if got.Spec.OrphanPolicy != v1alpha1.OrphanRetain {
		t.Errorf("orphanPolicy = %q, want %q; the apiserver did not apply the default, so a "+
			"pool an operator never configured is not provably opted OUT of releasing "+
			"orphaned volumes", got.Spec.OrphanPolicy, v1alpha1.OrphanRetain)
	}
}

// TestOrphanPolicyRejectsAnUnknownValue pins the enum, as
// TestLegacyGCPolicyRejectsAnUnknownValue does.
func TestOrphanPolicyRejectsAnUnknownValue(t *testing.T) {
	pool := validPool("orphan-badvalue")
	pool.Spec.OrphanPolicy = v1alpha1.OrphanPolicy("delete")
	err := k8sClient.Create(ctx, pool)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		t.Fatal("the apiserver accepted orphanPolicy \"delete\"; the enum is case-sensitive " +
			"and a typo must be refused rather than read as Retain")
	}
	if !strings.Contains(err.Error(), "orphanPolicy") {
		t.Errorf("rejection did not name the field: %v", err)
	}
}

// TestOrphanPolicyAcceptsDelete is the acceptance half.
func TestOrphanPolicyAcceptsDelete(t *testing.T) {
	pool := validPool("orphan-accepts-delete")
	pool.Spec.OrphanPolicy = v1alpha1.OrphanDelete
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("the apiserver REFUSED the one value that turns release on: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })
}

// TestOrphanGracePeriodDefaultsToOneHour: the field is a POINTER to a
// metav1.Duration precisely so that a typed create can omit it and the
// apiserver can default it (a value-typed Duration marshals as "0s"
// under omitempty, because a struct is never empty). This proves the
// omission and the default compose: a pool created without the field
// reads back 1h, not nil and not 0s.
func TestOrphanGracePeriodDefaultsToOneHour(t *testing.T) {
	pool := validPool("orphan-grace-default")
	pool.Spec.OrphanGracePeriod = nil
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("creating the pool: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool.Name}, &got); err != nil {
		t.Fatalf("reading the pool back: %v", err)
	}
	if got.Spec.OrphanGracePeriod == nil || got.Spec.OrphanGracePeriod.Duration != time.Hour {
		t.Errorf("orphanGracePeriod = %v, want 1h; either the default did not apply or the "+
			"field is not a pointer any more", got.Spec.OrphanGracePeriod)
	}
}

// TestOrphanGracePeriodAcceptsMinutes: the acceptance half for a value
// an operator would actually write.
func TestOrphanGracePeriodAcceptsMinutes(t *testing.T) {
	pool := validPool("orphan-grace-30m")
	pool.Spec.OrphanGracePeriod = &metav1.Duration{Duration: 30 * time.Minute}
	if err := k8sClient.Create(ctx, pool); err != nil {
		t.Fatalf("the apiserver refused orphanGracePeriod 30m: %v", err)
	}
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	var got v1alpha1.LocalVolumePool
	if err := k8sClient.Get(ctx, client.ObjectKey{Name: pool.Name}, &got); err != nil {
		t.Fatalf("reading the pool back: %v", err)
	}
	if got.Spec.OrphanGracePeriod == nil || got.Spec.OrphanGracePeriod.Duration != 30*time.Minute {
		t.Errorf("orphanGracePeriod = %v, want 30m", got.Spec.OrphanGracePeriod)
	}
}

// TestOrphanGracePeriodRejectsANegativeDuration pins the CEL rule. A negative grace is
// meaningless and the reaper clamps it to zero anyway
// (internal/policy/reaper's GraceFor), so this rule is belt-and-braces; the
// rule's REAL job is the next test's.
func TestOrphanGracePeriodRejectsANegativeDuration(t *testing.T) {
	pool := validPool("orphan-grace-negative")
	pool.Spec.OrphanGracePeriod = &metav1.Duration{Duration: -time.Hour}
	err := k8sClient.Create(ctx, pool)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })
		t.Fatal("the apiserver accepted orphanGracePeriod -1h")
	}
	if !strings.Contains(err.Error(), "orphanGracePeriod") {
		t.Errorf("rejection did not name the field: %v", err)
	}
}

// TestOrphanGracePeriodRejectsAnUnparseableString is the rule's real
// job. The CRD types the field as a plain string, so without a rule the
// apiserver STORES "forever" verbatim -- and every typed client in the
// cluster then fails to decode every LocalVolumePool on Get and List
// (json: invalid duration), poisoning the kind for the controller and
// every node agent at once.
func TestOrphanGracePeriodRejectsAnUnparseableString(t *testing.T) {
	pool := validPool("orphan-grace-garbage")
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("localvolume.k8s.maxf.dev/v1alpha1")
	u.SetKind("LocalVolumePool")
	u.SetName(pool.Name)
	if err := unstructured.SetNestedField(u.Object, pool.Spec.Path, "spec", "path"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(u.Object, int64(pool.Spec.ProjectIDRange.Start), "spec", "projectIDRange", "start"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(u.Object, int64(pool.Spec.ProjectIDRange.End), "spec", "projectIDRange", "end"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(u.Object, "forever", "spec", "orphanGracePeriod"); err != nil {
		t.Fatal(err)
	}
	err := k8sClient.Create(ctx, u)
	if err == nil {
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, u) })
		t.Fatal("the apiserver STORED orphanGracePeriod \"forever\"; every typed Get and List " +
			"of LocalVolumePool now fails to decode, cluster-wide")
	}
	if !strings.Contains(err.Error(), "orphanGracePeriod") {
		t.Errorf("rejection did not name the field: %v", err)
	}
}
