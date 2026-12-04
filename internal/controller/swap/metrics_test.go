// SPDX-License-Identifier: Apache-2.0

package swap

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/swap"
	"github.com/uubk/local-volume-csi/internal/policy/swap/swaptest"
)

// fakeClientWith builds a fake controller-runtime client seeded with
// objs, for the Collector tests below -- which need a client, unlike
// internal/policy/swap's table, which drives policy.Evaluate directly off slices.
func fakeClientWith(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// gather registers the collector on a PEDANTIC registry and returns the
// families it produced. Pedantic rather than plain: it validates
// descriptor consistency and duplicate series at test time, which is the
// failure mode that otherwise takes down the whole /metrics endpoint in
// production rather than just this series.
func gather(t *testing.T, c prometheus.Collector) []*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("registering the collector: %v", err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v -- a duplicate series here is what makes promhttp fail the "+
			"ENTIRE /metrics endpoint, not just this collector", err)
	}
	return families
}

// seriesFor returns the metrics of one named family, or nil.
func seriesFor(families []*dto.MetricFamily, name string) []*dto.Metric {
	for _, f := range families {
		if f.GetName() == name {
			return f.GetMetric()
		}
	}
	return nil
}

// labelOf reads one label value off a metric.
func labelOf(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

// seriesWithLabels finds the one series in series whose labels match
// every entry in want, or nil.
func seriesWithLabels(series []*dto.Metric, want map[string]string) *dto.Metric {
outer:
	for _, m := range series {
		for k, v := range want {
			if labelOf(m, k) != v {
				continue outer
			}
		}
		return m
	}
	return nil
}

// assertSeries finds the one series in family named name whose labels
// match want and asserts its gauge value equals wantValue.
func assertSeries(t *testing.T, families []*dto.MetricFamily, name string, want map[string]string, wantValue float64) {
	t.Helper()
	series := seriesFor(families, name)
	m := seriesWithLabels(series, want)
	if m == nil {
		t.Fatalf("no series in %s with labels %v; series found: %+v", name, want, series)
	}
	if got := m.GetGauge().GetValue(); got != wantValue {
		t.Errorf("%s%v value = %v, want %v", name, want, got, wantValue)
	}
}

// inFlightVolume is row 1 with no obstruction: swap in
// flight, the tenant's original claim still bound to the legacy PV, not
// terminating, and no pod referencing it -- policy.Evaluate's row-1 branch
// returns policy.StepDeleteClaim, which classify (metrics.go)
// counts as InFlight. Returns the volume, its legacy PV and its claim,
// all sharing name so the fixtures actually describe one volume rather
// than three unrelated objects.
func inFlightVolume(name string) (*v1alpha1.LocalVolume, *corev1.PersistentVolume, *corev1.PersistentVolumeClaim) {
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	claim := swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name)
	return volume, pv, claim
}

// TestCollectorDistinguishesInFlightFromRefused: a gauge that counts only refusals
// cannot tell an operator whether a migration is progressing or has stalled,
// which is exactly the defect recorded against the legacy-GC burn-down
// gauge (localvolume_legacy_uncollected counts refusals only).
func TestCollectorDistinguishesInFlightFromRefused(t *testing.T) {
	progressing, progressingPV, progressingClaim := inFlightVolume("vol-inflight")

	refusedName := "vol-refused"
	refused, refusedPV, refusedClaim := inFlightVolume(refusedName)
	pod := swaptest.PodUsing(swaptest.ClaimNamespace, "app-pod", refusedClaim.Name)

	c := fakeClientWith(
		progressing, progressingPV, progressingClaim,
		refused, refusedPV, refusedClaim, pod,
	)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "InFlight"}, 1)
	assertSeries(t, families, "localvolume_swap_pending",
		map[string]string{"state": string(policy.RefusalClaimInUse)}, 1)
}

// TestCollectorAggregatesRefusalsRatherThanOnePerVolume: two volumes refused for
// the SAME reason must produce
// ONE series with value 2, not two series -- the wrong implementation is
// one series per volume, which internal/controller/legacygc/metrics.go's own doc
// names as the shape that makes Registry.Gather() reject a duplicate and
// take the whole /metrics endpoint down via promhttp.HTTPErrorOnError.
func TestCollectorAggregatesRefusalsRatherThanOnePerVolume(t *testing.T) {
	volA, pvA, claimA := inFlightVolume("vol-a")
	volB, pvB, claimB := inFlightVolume("vol-b")
	podA := swaptest.PodUsing(swaptest.ClaimNamespace, "app-pod-a", claimA.Name)
	podB := swaptest.PodUsing(swaptest.ClaimNamespace, "app-pod-b", claimB.Name)

	c := fakeClientWith(volA, pvA, claimA, podA, volB, pvB, claimB, podB)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	series := seriesFor(families, "localvolume_swap_pending")
	claimInUse := seriesWithLabels(series, map[string]string{"state": string(policy.RefusalClaimInUse)})
	if claimInUse == nil {
		t.Fatalf("no series for state=%q; series: %+v", policy.RefusalClaimInUse, series)
	}
	count := 0
	for _, m := range series {
		if labelOf(m, "state") == string(policy.RefusalClaimInUse) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d series for state=%q, want 1 -- two volumes collided on this state "+
			"and must be counted, not rendered as separate series", count, policy.RefusalClaimInUse)
	}
	if got := claimInUse.GetGauge().GetValue(); got != 2 {
		t.Errorf("state=%q value = %v, want 2", policy.RefusalClaimInUse, got)
	}
}

// A terminating claim can block indefinitely without a refusal reason.
func TestCollectorMarksEveryStepWaitCauseWedged(t *testing.T) {
	name := "vol-waiting"
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	claim := swaptest.TerminatingClaim(swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name))

	c := fakeClientWith(volume, pv, claim)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "Wedged"}, 1)
}

// withEmptyFormerPVUID clears spec.swap.formerPVUID. deleteVolume preconditions
// its Delete on this field, and an empty value can never match a real
// PersistentVolume's UID (the apiserver assigns every object a non-empty
// one), so a volume in this shape wedges at policy.StepDeleteVolume forever,
// with no event and no code path that clears it.
func withEmptyFormerPVUID(lv *v1alpha1.LocalVolume) *v1alpha1.LocalVolume {
	lv = lv.DeepCopy()
	lv.Spec.Swap.FormerPVUID = ""
	return lv
}

// StepDeleteVolume cannot progress without the former PV UID.
func TestCollectorMarksEmptyFormerPVUIDWedged(t *testing.T) {
	name := "vol-empty-uid"
	volume := withEmptyFormerPVUID(swaptest.WithSwap(swaptest.AdoptedVolume(name)))
	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	// claim == nil: no PersistentVolumeClaim object is created, matching
	// the claim == nil, pv != nil, legacySource(pv) fallthrough
	// (policy.Evaluate's last return) that produces policy.StepDeleteVolume.

	c := fakeClientWith(volume, pv)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "Wedged"}, 1)
}

// Capture refuses a missing claim after policy evaluation; the gauge must
// report the same refusal as the event.
func TestCollectorLabelsSwapNoClaim(t *testing.T) {
	name := "vol-no-claim"
	volume := swaptest.AdoptedVolume(name)
	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	// No PersistentVolumeClaim is created: swaptest.AdoptedVolume names
	// swaptest.TenantClaimName(name) in swaptest.ClaimNamespace, but nothing at that
	// namespace/name exists in the fake client.

	c := fakeClientWith(volume, pv)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending",
		map[string]string{"state": string(policy.RefusalSwapNoClaim)}, 1)
}

// TestCollectorIgnoresVolumesWithNoSwapRequested keeps the gauge honest:
// an untouched, fully-adopted volume with no trigger and no spec.swap
// must not appear at all -- policy.StepIgnore's own doc: "Silent
// by design."
func TestCollectorIgnoresVolumesWithNoSwapRequested(t *testing.T) {
	name := "vol-untouched"
	volume := swaptest.AdoptedVolume(name)
	pv := swaptest.WithoutTrigger(swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name))
	claim := swaptest.BoundClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name)

	c := fakeClientWith(volume, pv, claim)
	// ONE assertion, matching internal/controller/legacygc/metrics_test.go's own
	// TestCollectorEmitsNothingWhenNothingIsStranded: absent, not
	// zero-valued. An operator alerting on this needs to know which.
	if families := gather(t, &Collector{Reader: c, APIReader: c}); len(families) != 0 {
		t.Errorf("expected NO metric family when nothing is pending, got %d", len(families))
	}
}

// TestCollectorMarksBinderCatchUpInFlight: a healthy row-4 aftermath with the
// binder catching up must read InFlight,
// not Wedged. swaptest.BoundClaimNotYetBound's own doc is the
// citation: this is "what every row 4 -> row 5 transition genuinely
// passes through while the binder catches up", not an edge case.
func TestCollectorMarksBinderCatchUpInFlight(t *testing.T) {
	name := "vol-binder-catchup"
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	pv := swaptest.CsiPV(name)
	claim := swaptest.BoundClaimNotYetBound(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name)

	c := fakeClientWith(volume, pv, claim)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "InFlight"}, 1)
}

// withStorageClassName sets Spec.StorageClassName on a claim fixture --
// none of swaptest's own claim builders set it, and this test
// needs a claim that NAMES a class rather than one that names none.
func withStorageClassName(pvc *corev1.PersistentVolumeClaim, name string) *corev1.PersistentVolumeClaim {
	pvc = pvc.DeepCopy()
	pvc.Spec.StorageClassName = &name
	return pvc
}

// TestCollectorMarksNoStorageClassRefusal: a captured claim naming a vanished
// StorageClass must read NoStorageClass,
// not InFlight. policy.RefusalNoStorageClass's own doc says it is
// "produced only [by capture()]" -- classify replicates that exact check
// because policy.Evaluate's signature carries no StorageClass list to reach the
// conclusion itself.
func TestCollectorMarksNoStorageClassRefusal(t *testing.T) {
	name := "vol-missing-class"
	volume := swaptest.AdoptedVolume(name)
	pv := swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)
	claim := withStorageClassName(swaptest.PendingClaim(swaptest.ClaimNamespace, swaptest.TenantClaimName(name)), "swap-class-does-not-exist")

	c := fakeClientWith(volume, pv, claim)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending",
		map[string]string{"state": string(policy.RefusalNoStorageClass)}, 1)
}

// TestCollectorMarksPoolMissingRefusal covers the worst case: a pool deleted
// mid-flight, with the PV and PVC already gone, must read PoolMissing rather than
// InFlight. policy.Evaluate's claim == nil, pv == nil
// fallthrough is reachable only once BOTH the tenant's
// PersistentVolume and PersistentVolumeClaim are already deleted, so
// spec.swap is the only record of how to rebuild them -- naked and, from
// classify's own doc, otherwise indistinguishable from healthy progress.
func TestCollectorMarksPoolMissingRefusal(t *testing.T) {
	name := "vol-missing-pool"
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	// No PersistentVolume, no PersistentVolumeClaim, no LocalVolumePool
	// is created: policy.Evaluate reaches policy.StepCreateReplacement (its
	// "claim == nil: rows 2-4" block, "if pv == nil" branch), and the
	// pool volume.Spec.PoolName names no longer exists.

	c := fakeClientWith(volume)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending",
		map[string]string{"state": string(policy.RefusalPoolMissing)}, 1)
}

// TestCollectorReportsListFailureRatherThanSilence catches a swallowed
// List error, matching internal/controller/legacygc/metrics_test.go's own test of
// the same name and for the same reason: a List failure (RBAC drift, an
// informer desync, a cache not yet synced at startup) must not read the
// same as TestCollectorIgnoresVolumesWithNoSwapRequested's success case
// -- zero series, zero families -- or the one gauge built to show a stuck
// migration would itself go blind silently.
func TestCollectorReportsListFailureRatherThanSilence(t *testing.T) {
	name := "vol-a"
	base := fakeClientWith(swaptest.WithSwap(swaptest.AdoptedVolume(name)), swaptest.LegacyPV(name, swaptest.TestPoolPath+"/"+name)).(client.WithWatch)

	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
				return errors.New("simulated informer desync")
			}
			return c.List(ctx, list, opts...)
		},
	})

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(&Collector{Reader: failing}); err != nil {
		t.Fatalf("registering the collector: %v", err)
	}
	families, err := reg.Gather()

	if err == nil {
		t.Fatal("Gather returned no error for a List failure -- a swallowed List error would " +
			"make an inability to see indistinguishable from 'nothing is pending'")
	}
	if series := seriesFor(families, "localvolume_swap_pending"); len(series) != 0 {
		t.Errorf("got %d series despite a List failure, want none -- an invalid metric must "+
			"not also carry a fabricated count", len(series))
	}
}

// TestCollectorReportsPodListFailureRatherThanSilence is
// TestCollectorReportsListFailureRatherThanSilence's counterpart for the
// per-namespace Pod List (metrics.go's Collector doc): that
// List goes through APIReader, a second client, and a failure there must
// surface exactly like every other List failure above -- not be masked by
// falling back to an empty Pod slice, which classify would then read as
// "no pod references the claim" and wrongly advance past row 1's refusal.
func TestCollectorReportsPodListFailureRatherThanSilence(t *testing.T) {
	volume, pv, claim := inFlightVolume("vol-a")
	base := fakeClientWith(volume, pv, claim).(client.WithWatch)

	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok {
				return errors.New("simulated apiserver timeout")
			}
			return c.List(ctx, list, opts...)
		},
	})

	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(&Collector{Reader: base, APIReader: failing}); err != nil {
		t.Fatalf("registering the collector: %v", err)
	}
	families, err := reg.Gather()

	if err == nil {
		t.Fatal("Gather returned no error for a Pod List failure -- a swallowed error here would " +
			"let classify treat 'the claim's pods are unknown' as 'no pod uses the claim'")
	}
	if series := seriesFor(families, "localvolume_swap_pending"); len(series) != 0 {
		t.Errorf("got %d series despite a Pod List failure, want none -- an invalid metric must "+
			"not also carry a fabricated count", len(series))
	}
}

// staleClaimRefPV is swaptest.CsiPV(name) whose claimRef names the tenant's
// claim by namespace and name but carries the original claim's UID. The binder
// refuses the recreated claim with FailedBinding because its UID differs.
func staleClaimRefPV(name string) *corev1.PersistentVolume {
	pv := swaptest.CsiPV(name)
	pv.Spec.ClaimRef = &corev1.ObjectReference{
		Kind: "PersistentVolumeClaim", Namespace: swaptest.ClaimNamespace, Name: swaptest.TenantClaimName(name), UID: "uid-stale",
	}
	return pv
}

// TestCollectorMarksAClaimStuckBehindAStaleClaimRefWedged: before the stale-claimRef
// discriminator existed, this state read InFlight forever.
func TestCollectorMarksAClaimStuckBehindAStaleClaimRefWedged(t *testing.T) {
	name := "vol-stale-claimref"
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	pv := staleClaimRefPV(name)
	claim := swaptest.BoundClaimNotYetBound(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name)
	claim.UID = "uid-fresh"

	c := fakeClientWith(volume, pv, claim)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "Wedged"}, 1)
}

// TestCollectorMarksTheBindersOwnMidBindInFlight is the other direction. The binder
// writes the PV's claimRef with the claim's UID and the claim's Status.Phase in two
// separate calls, so a PV whose claimRef UID EQUALS the claim's, with the claim
// still Pending, is a healthy swap PART-WAY THROUGH that sequence.
func TestCollectorMarksTheBindersOwnMidBindInFlight(t *testing.T) {
	name := "vol-midbind"
	volume := swaptest.WithSwap(swaptest.AdoptedVolume(name))
	pv := staleClaimRefPV(name)
	pv.Spec.ClaimRef.UID = "uid-fresh"
	claim := swaptest.BoundClaimNotYetBound(swaptest.ClaimNamespace, swaptest.TenantClaimName(name), name)
	claim.UID = "uid-fresh"

	c := fakeClientWith(volume, pv, claim)
	families := gather(t, &Collector{Reader: c, APIReader: c})

	assertSeries(t, families, "localvolume_swap_pending", map[string]string{"state": "InFlight"}, 1)
}
