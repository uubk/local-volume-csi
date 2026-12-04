// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	policy "github.com/uubk/local-volume-csi/internal/policy/legacygc"
)

// uncollectedDesc is a COUNT aggregated by reason and node, deliberately
// not one series per PersistentVolume.
var uncollectedDesc = prometheus.NewDesc(
	"localvolume_legacy_uncollected",
	"Stranded legacy PersistentVolumes (provisioned-by rancher.io/local-path, Released, "+
		"reclaimPolicy Delete) that this driver has NOT collected, counted by refusal reason "+
		"and node. PolicyRetain is the default configuration and is counted here precisely "+
		"because it emits no event -- this is the only surface on which an operator who has "+
		"not opted in can see how much is waiting. Both controller replicas export identical "+
		"series distinguished by the pod label; aggregate with max(), not sum().",
	[]string{"reason", "node"}, nil,
)

// Collector is the legacy-GC burn-down collector. It reads through the
// manager's cached client: the cluster-wide PersistentVolume informer is
// already paid for by the adoption reconciler, so this adds no watch.
type Collector struct {
	Reader client.Reader
}

var _ prometheus.Collector = (*Collector)(nil)

// Describe sends the one series descriptor unconditionally, which is what
// makes this a CHECKED collector under the registry's consistency check
// -- Collect can never emit a metric against a Desc that was not
// declared here.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) { ch <- uncollectedDesc }

// Collect Lists every object Evaluate needs and derives the aggregated
// counts from it in one pass. A List error is reported through
// prometheus.NewInvalidMetric rather than swallowed, matching
// internal/controller/metrics.Collector's own precedent: an empty localvolume_legacy_uncollected family is
// indistinguishable from "nothing is stranded" --
// TestCollectorEmitsNothingWhenNothingIsStranded pins exactly that
// absent-family shape as the SUCCESS case -- so a List failure (RBAC
// drift, informer desync, a cache not yet synced at startup) must not
// read as clean.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx := context.Background()

	var pvs corev1.PersistentVolumeList
	if err := c.Reader.List(ctx, &pvs); err != nil {
		ch <- prometheus.NewInvalidMetric(uncollectedDesc, fmt.Errorf("listing PersistentVolumes: %w", err))
		return
	}
	var volumes v1alpha1.LocalVolumeList
	if err := c.Reader.List(ctx, &volumes); err != nil {
		ch <- prometheus.NewInvalidMetric(uncollectedDesc, fmt.Errorf("listing LocalVolumes: %w", err))
		return
	}
	var nodes corev1.NodeList
	if err := c.Reader.List(ctx, &nodes); err != nil {
		ch <- prometheus.NewInvalidMetric(uncollectedDesc, fmt.Errorf("listing Nodes: %w", err))
		return
	}
	var pools v1alpha1.LocalVolumePoolList
	if err := c.Reader.List(ctx, &pools); err != nil {
		ch <- prometheus.NewInvalidMetric(uncollectedDesc, fmt.Errorf("listing LocalVolumePools: %w", err))
		return
	}
	var nodeStatusList v1alpha1.LocalVolumeNodeList
	if err := c.Reader.List(ctx, &nodeStatusList); err != nil {
		ch <- prometheus.NewInvalidMetric(uncollectedDesc, fmt.Errorf("listing LocalVolumeNodes: %w", err))
		return
	}

	byName := make(map[string]*v1alpha1.LocalVolume, len(volumes.Items))
	for i := range volumes.Items {
		byName[volumes.Items[i].Name] = &volumes.Items[i]
	}
	statusByNode := make(map[string]*v1alpha1.LocalVolumeNode, len(nodeStatusList.Items))
	for i := range nodeStatusList.Items {
		statusByNode[nodeStatusList.Items[i].Name] = &nodeStatusList.Items[i]
	}

	type key struct{ reason, node string }
	counts := map[key]int{}

	for i := range pvs.Items {
		pv := &pvs.Items[i]
		if !policy.Ours(pv) {
			continue
		}
		// The interlock inputs are already in hand: pvs.Items and
		// volumes.Items are Listed above for this same pass, so this
		// needs no THIRD List to agree with the reconciler about what
		// counts as a collision.
		verdict := policy.Evaluate(pv, byName[pv.Name], nodes.Items, pools.Items, statusByNode,
			pvs.Items, volumes.Items)
		if verdict.Disposition != policy.DispositionRefuse {
			continue
		}
		counts[key{string(verdict.Refusal), verdict.NodeName}]++
	}

	for k, n := range counts {
		ch <- prometheus.MustNewConstMetric(
			uncollectedDesc, prometheus.GaugeValue, float64(n), k.reason, k.node)
	}
}
