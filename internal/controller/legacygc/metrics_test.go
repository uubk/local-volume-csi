// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	policy "github.com/uubk/local-volume-csi/internal/policy/legacygc"
)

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

// seriesWithLabels finds the one series in a family whose (reason, node)
// labels match, or nil. Used by the aggregation test to check the VALUE
// landed on the right series rather than merely counting series.
func seriesWithLabels(series []*dto.Metric, reason, node string) *dto.Metric {
	for _, m := range series {
		if labelOf(m, "reason") == reason && labelOf(m, "node") == node {
			return m
		}
	}
	return nil
}

// TestCollectorCountsStrandedPVsByReason asserts aggregation, not
// per-volume series -- the wrong implementation it names is one series
// per PV, which is both a cardinality problem and, when two PVs share
// their labels, a Gather() error that takes the entire /metrics endpoint
// down with it.
func TestCollectorCountsStrandedPVsByReason(t *testing.T) {
	pool := poolWithGC(v1alpha1.LegacyGCRetain)
	c := fakeClientWith(
		legacyPV(releasedDeletePolicy, named("pv-outside-a"), atPath("/mnt/upstream/pv-outside-a")),
		legacyPV(releasedDeletePolicy, named("pv-outside-b"), atPath("/mnt/upstream/pv-outside-b")),
		legacyPV(releasedDeletePolicy, named("pv-retained")), // default path, inside the pool
		&pool,
	)
	families := gather(t, &Collector{Reader: c})

	series := seriesFor(families, "localvolume_legacy_uncollected")
	if len(series) != 2 {
		t.Fatalf("got %d series, want 2 (one per distinct (reason,node) pair, not one per PV)", len(series))
	}

	outside := seriesWithLabels(series, string(policy.Refusal(adoption.RefusalPathOutsideEveryPool)), testNode)
	if outside == nil {
		t.Fatalf("no series for reason=%q node=%q; series: %+v", policy.Refusal(adoption.RefusalPathOutsideEveryPool), testNode, series)
	}
	if got := outside.GetGauge().GetValue(); got != 2 {
		t.Errorf("PathOutsideEveryPool/%s value = %v, want 2 -- two PVs collided on this "+
			"(reason,node) pair and must be counted, not rendered as separate series", testNode, got)
	}

	retain := seriesWithLabels(series, string(policy.RefusalPolicyRetain), testNode)
	if retain == nil {
		t.Fatalf("no series for reason=%q node=%q; series: %+v", policy.RefusalPolicyRetain, testNode, series)
	}
	if got := retain.GetGauge().GetValue(); got != 1 {
		t.Errorf("PolicyRetain/%s value = %v, want 1", testNode, got)
	}
}

// TestCollectorCountsPolicyRetainEvenThoughItIsNotEvented is the reason
// this gauge exists at all. RefusalPolicyRetain deliberately emits no
// event (Notify returns false), so without it the default configuration
// is completely invisible: an operator who has not opted in has no way to
// see how much is waiting for them.
func TestCollectorCountsPolicyRetainEvenThoughItIsNotEvented(t *testing.T) {
	pool := poolWithGC(v1alpha1.LegacyGCRetain)
	c := fakeClientWith(legacyPV(releasedDeletePolicy, named("pvc-a")), &pool)
	families := gather(t, &Collector{Reader: c})

	series := seriesFor(families, "localvolume_legacy_uncollected")
	if len(series) != 1 {
		t.Fatalf("got %d series, want 1. RefusalPolicyRetain emits NO event by design, so "+
			"this gauge is the only surface on which an operator who has not opted in can "+
			"see how much is waiting for them", len(series))
	}
	if got := labelOf(series[0], "reason"); got != string(policy.RefusalPolicyRetain) {
		t.Errorf("reason label = %q, want %q", got, policy.RefusalPolicyRetain)
	}
	if series[0].GetGauge().GetValue() != 1 {
		t.Errorf("value = %v, want 1", series[0].GetGauge().GetValue())
	}
}

// TestCollectorIgnoresPVsThatAreNotOurs keeps the gauge honest. A
// collector counting every Released PV in the cluster would report a
// backlog that has nothing to do with this driver.
func TestCollectorIgnoresPVsThatAreNotOurs(t *testing.T) {
	pool := poolWithGC(v1alpha1.LegacyGCDelete)
	c := fakeClientWith(
		legacyPV(boundDeletePolicy, named("pvc-bound")),
		legacyPV(releasedDeletePolicy, named("pvc-other"), provisionedBy("ebs.csi.aws.com")),
		legacyPV(releasedRetainPolicy, named("pvc-retain")),
		&pool,
	)
	if families := gather(t, &Collector{Reader: c}); len(seriesFor(families,
		"localvolume_legacy_uncollected")) != 0 {
		t.Error("the gauge counted PersistentVolumes this driver has no claim on; a " +
			"backlog figure that includes another CSI driver's stranded volumes, or " +
			"volumes an operator deliberately set Retain to protect, is worse than none")
	}
}

// TestCollectorEmitsNothingWhenNothingIsStranded pins the empty case. A
// collector that emitted a zero-valued series per known reason would be
// defensible, but this one does not, and an operator alerting on
// absent-vs-zero needs to know which.
func TestCollectorEmitsNothingWhenNothingIsStranded(t *testing.T) {
	pool := poolWithGC(v1alpha1.LegacyGCDelete)
	c := fakeClientWith(legacyPV(releasedDeletePolicy, named("pvc-collectable")), &pool)
	if families := gather(t, &Collector{Reader: c}); len(families) != 0 {
		t.Errorf("expected NO metric family when nothing is stranded, got %d. The gauge "+
			"measures what is STUCK; counting a volume that is about to be collected "+
			"makes the burn-down never reach zero", len(families))
	}
}

// An incomplete scrape must not look like a successful scrape with no stranded volumes.
func TestCollectorReportsListFailureRatherThanSilence(t *testing.T) {
	pool := poolWithGC(v1alpha1.LegacyGCDelete)
	// fakeClientWith's declared return type is the narrower client.Client,
	// but the fake.NewClientBuilder client it hands back also implements
	// client.WithWatch, which interceptor.NewClient requires.
	base := fakeClientWith(legacyPV(releasedDeletePolicy, named("pvc-a")), &pool).(client.WithWatch)

	// Fail the last List call after the other caches have returned data.
	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*v1alpha1.LocalVolumeNodeList); ok {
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
		t.Fatal("Gather returned no error for a List failure. The current shipped code " +
			"(a bare `return` on List error) makes an inability to see indistinguishable " +
			"from \"nothing is stranded\" -- this gauge's ONE surface for an operator who " +
			"has not opted into legacy GC would silently read clean while actually blind")
	}
	if series := seriesFor(families, "localvolume_legacy_uncollected"); len(series) != 0 {
		t.Errorf("got %d series despite a List failure, want none -- an invalid metric must "+
			"not also carry a fabricated count", len(series))
	}
}
