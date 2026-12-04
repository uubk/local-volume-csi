// SPDX-License-Identifier: Apache-2.0

// Package metrics implements fifteen series: five burn-down gauges and ten
// exhaustion gauges. The burn-down ones are what an operator watches while
// migrating adopted volumes off the legacy provisioner and onto enforced quotas.
package metrics

import (
	"context"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// labelNames is shared by the two per-volume series: the volume's own
// name, PVC namespace, PVC name, node and pool. The first is a
// deliberate addition beyond the four-label set, added after testing found that two
// LocalVolumes with spec.claim == nil sharing a node and pool render
// identical label sets under the original four, which
// prometheus.Registry.Gather() rejects as a duplicate series and which
// controller-runtime's promhttp.HTTPErrorOnError turns into the WHOLE
// /metrics endpoint failing, not just these three. Confirmed reachable
// through ordinary adoption, not just hand-made objects:
// internal/controller/adoption's claimFrom returns nil whenever the source PV's
// claimRef is absent OR partial, so two Released or never-bound PVs
// landing on the same node and pool is enough.
//
// "name" is LocalVolume's own metadata.name. It cannot collide: the
// kind is cluster-scoped (+kubebuilder:resource:scope=Cluster,
// localvolume_types.go), so metadata.name is unique across the whole
// object set regardless of claim or phase -- a stronger guarantee than
// "the other four usually differ". It costs nothing in cardinality:
// these series are already one-per-volume, so a fifth per-volume label
// does not multiply anything. And it is the identifier an operator actually
// reads: LocalVolume.Name == PersistentVolume.Name, so this label is exactly
// what `kubectl get localvolumes` and `kubectl get pv` both show.
//
// A volume with spec.claim == nil (never bound to a PVC: hand-made, a
// legacy-GC cleanup record, or the claimFrom case just above -- NOT a
// retained volume, which keeps the claim it was serving) still produces
// a series, with the two PVC labels empty, rather than being dropped --
// a volume with no claim is exactly what an operator hunting stragglers
// needs to see. The name label is what keeps that choice safe now: two
// such volumes stay two distinct series.
var labelNames = []string{"name", "pvc_namespace", "pvc_name", "node", "pool"}

var (
	usedBytesDesc = prometheus.NewDesc(
		"localvolume_used_bytes",
		"Bytes used by one LocalVolume (status.usedBytes). A Stamping volume contributes its "+
			"partial total rather than being dropped. Both controller replicas "+
			"export identical series distinguished by the pod label; aggregate with max(), "+
			"not sum().",
		labelNames, nil,
	)

	requestedBytesDesc = prometheus.NewDesc(
		"localvolume_requested_bytes",
		"spec.requestedBytes for one LocalVolume, the size the burn-down is measured against. "+
			"Same replica-duplication caveat as localvolume_used_bytes: aggregate with max(), "+
			"not sum().",
		labelNames, nil,
	)

	// exceedingRequestTotalDesc carries no labels: it is the single
	// cluster-wide aggregate, not a per-volume series.
	exceedingRequestTotalDesc = prometheus.NewDesc(
		"localvolume_exceeding_request_total",
		"Cluster-wide count of LocalVolumes with status.exceedsRequest true, counting only "+
			"volumes whose usage is FINAL (phase Ready); the burn-down gauge to alert on and "+
			"watch drain to zero. A volume in any other phase is excluded in BOTH directions "+
			"-- it counts neither as exceeding nor as compliant -- because exceedsRequest is "+
			"then computed from partial or stale usage and may read either way while the "+
			"volume genuinely exceeds. Stamping is the walk; Pending is the "+
			"common one, written by every recoverable node-agent error. So the migration is "+
			"not done until this is zero AND no volume is left outside Ready -- with Retained "+
			"the exception that is RESOLVED rather than waited on: its PersistentVolume is "+
			"Released with nothing coming to delete it -- the operator's own reclaimPolicy "+
			"Retain, or Delete on a PersistentVolume this driver did not provision -- and "+
			"it clears only by rebinding or reclaiming the volume "+
			"(https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/). Despite the "+
			"_total suffix this is a gauge, not a monotonic counter -- it must be able to "+
			"decrease as volumes are resolved. Both replicas export an identical value "+
			"distinguished by the pod label; aggregate with max(), not sum().",
		nil, nil,
	)

	// retainedTotalDesc carries no labels, in the shape of its sibling
	// above. Keyed on status.retainedAt, not
	// the phase: the field is the authoritative bit and the phase
	// follows it by one node reconcile.
	retainedTotalDesc = prometheus.NewDesc(
		"localvolume_retained_total",
		"Cluster-wide count of LocalVolumes marked retained -- status.retainedAt set by the "+
			"controller because the volume's PersistentVolume is Released with nothing coming to "+
			"delete it: its reclaimPolicy is Retain, or it is Delete on a "+
			"PersistentVolume this driver did not provision "+
			"(https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/). "+
			"Each holds its full pool reservation and is reclaimed only by "+
			"deleting the LocalVolume, so this is capacity nothing is using. Despite the _total "+
			"suffix this is a gauge, not a monotonic counter -- it decreases as volumes are "+
			"rebound or reclaimed. Both replicas export an identical value distinguished by the "+
			"pod label; aggregate with max(), not sum().",
		nil, nil,
	)

	// orphanedTotalDesc carries no labels, in the shape of its two
	// siblings. Keyed on status.orphanedAt,
	// not the phase: the field is the authoritative bit, and the phase
	// can lag it by one agent pass in either direction.
	orphanedTotalDesc = prometheus.NewDesc(
		"localvolume_orphaned_total",
		"Cluster-wide count of LocalVolumes marked orphaned -- status.orphanedAt set by the "+
			"controller because no Node carries the volume's identity under its pool's "+
			"nodeIdentityKey. Each is held under the pool's orphanPolicy (Retain by "+
			"default); see https://localvolume.k8s.maxf.dev/docs/runbooks/orphaned-volumes/. "+
			"Despite the _total suffix this is a gauge, not a monotonic counter -- it decreases "+
			"as nodes return or volumes are released. Both replicas export an identical value "+
			"distinguished by the pod label; aggregate with max(), not sum().",
		nil, nil,
	)
)

// nodeLabels and poolLabels are the label sets for the ten exhaustion gauges:
// one per node, one per node+pool.
var (
	nodeLabels = []string{"node"}
	poolLabels = []string{"node", "pool"}

	nodeCapacityBytesDesc = prometheus.NewDesc("localvolume_node_capacity_bytes",
		"Σ totalBytes over a node's pools, deduplicated by filesystem (LocalVolumeNode.status.capacityBytes). "+
			"Both controller replicas export identical series distinguished by the pod label; aggregate with max(), not sum().",
		nodeLabels, nil)
	nodeAllocatedBytesDesc = prometheus.NewDesc("localvolume_node_allocated_bytes",
		"Σ reservationBytes booked on a node (status.allocatedBytes) -- what admission consumes; a small gap to used_bytes "+
			"is the signal overcommit is unsafe. Same replica caveat: max(), not sum().",
		nodeLabels, nil)
	nodeUsedBytesDesc = prometheus.NewDesc("localvolume_node_used_bytes",
		"Σ usedBytes over a node's volumes (status.usedBytes). Same replica caveat: max(), not sum().",
		nodeLabels, nil)
	nodeInodesTotalDesc = prometheus.NewDesc("localvolume_node_inodes_total",
		"Σ statfs f_files over a node's filesystems (status.inodesTotal). Same replica caveat: max(), not sum().",
		nodeLabels, nil)
	nodeInodesAllocatedDesc = prometheus.NewDesc("localvolume_node_inodes_allocated",
		"Σ inode RATINGS over a node's volumes (status.inodesAllocated); may exceed inodes_total, which is the "+
			"InodeCapacityOversubscribed warning. Same replica caveat: max(), not sum().",
		nodeLabels, nil)
	poolFilesystemTotalBytesDesc = prometheus.NewDesc("localvolume_pool_filesystem_total_bytes",
		"The pool's filesystem size from statfs (status.pools[].totalBytes). Absent for a pool whose inspection faulted. "+
			"Same replica caveat: max(), not sum().",
		poolLabels, nil)
	poolFilesystemAvailableBytesDesc = prometheus.NewDesc("localvolume_pool_filesystem_available_bytes",
		"The pool's filesystem free space from statfs (status.pools[].filesystemAvailBytes, Bavail) -- what a write sees; "+
			"the out-of-space taint keys on 100*(total-available)/total against the pool's highWaterPercent. "+
			"Absent for a faulted pool. Same replica caveat: max(), not sum().",
		poolLabels, nil)
	poolFilesystemInodesTotalDesc = prometheus.NewDesc("localvolume_pool_filesystem_inodes_total",
		"statfs f_files for the pool's filesystem (status.pools[].inodesTotal). Absent for a faulted pool. Same replica caveat.",
		poolLabels, nil)
	poolFilesystemInodesFreeDesc = prometheus.NewDesc("localvolume_pool_filesystem_inodes_free",
		"statfs f_ffree for the pool's filesystem (status.pools[].inodesFree); the taint's inode axis is "+
			"100*(total-free)/total. Absent for a faulted pool. Same replica caveat.",
		poolLabels, nil)
	nodeOutOfSpaceDesc = prometheus.NewDesc("localvolume_node_out_of_space",
		"1 while the localvolume.k8s.maxf.dev/out-of-space taint stands on the Node, read from the Node object itself "+
			"(so a taint the controller has not yet removed still shows); the effect is a label. Absent otherwise. "+
			"This is the alert for a stale taint. Same replica caveat: max(), not sum().",
		[]string{"node", "effect"}, nil)
)

// Collector is a prometheus.Collector over the LocalVolume informer
// cache. Reader is deliberately the narrow client.Reader interface
// rather than the full client.Client: this package only ever Lists, and
// the narrow interface is what lets tests hand it a fake client with no
// write surface.
type Collector struct {
	Reader client.Reader
}

var _ prometheus.Collector = (*Collector)(nil)

// Describe sends all fifteen series' descriptors, burn-down and exhaustion
// alike. All are always sent
// regardless of cluster state, which is what makes this a CHECKED
// collector under the registry's consistency check -- Collect below can
// never emit a metric against a Desc that was not declared here.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- usedBytesDesc
	ch <- requestedBytesDesc
	ch <- exceedingRequestTotalDesc
	ch <- retainedTotalDesc
	ch <- orphanedTotalDesc
	ch <- nodeCapacityBytesDesc
	ch <- nodeAllocatedBytesDesc
	ch <- nodeUsedBytesDesc
	ch <- nodeInodesTotalDesc
	ch <- nodeInodesAllocatedDesc
	ch <- poolFilesystemTotalBytesDesc
	ch <- poolFilesystemAvailableBytesDesc
	ch <- poolFilesystemInodesTotalDesc
	ch <- poolFilesystemInodesFreeDesc
	ch <- nodeOutOfSpaceDesc
}

// Collect Lists every LocalVolume from the cache and derives all five
// series from it in one pass. There is no reconcile loop and no
// intermediate cached state: every scrape re-reads the informer cache
// directly, so the exported numbers are only ever as stale as the cache
// itself, never additionally staled by a collector-side polling period.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	var list v1alpha1.LocalVolumeList
	if err := c.Reader.List(context.Background(), &list); err != nil {
		ch <- prometheus.NewInvalidMetric(usedBytesDesc, fmt.Errorf("listing LocalVolumes: %w", err))
		return
	}

	var exceeding float64
	var retained float64
	var orphaned float64
	for i := range list.Items {
		volume := &list.Items[i]

		// spec.claim is nil for a volume that was never bound to a PVC:
		// one made by hand, a legacy-GC cleanup record, or an
		// adopted volume whose source PV carried no usable claimRef.
		// Rendering empty labels rather than skipping the volume is
		// deliberate: such a volume is exactly what an operator hunting
		// stragglers needs to see, not a series that silently vanishes.
		var pvcNamespace, pvcName string
		if volume.Spec.Claim != nil {
			pvcNamespace = volume.Spec.Claim.Namespace
			pvcName = volume.Spec.Claim.Name
		}

		ch <- prometheus.MustNewConstMetric(usedBytesDesc, prometheus.GaugeValue,
			float64(volume.Status.UsedBytes),
			volume.Name, pvcNamespace, pvcName, volume.Spec.NodeID, volume.Spec.PoolName)
		ch <- prometheus.MustNewConstMetric(requestedBytesDesc, prometheus.GaugeValue,
			float64(volume.Spec.RequestedBytes),
			volume.Name, pvcNamespace, pvcName, volume.Spec.NodeID, volume.Spec.PoolName)

		// A volume whose usage is not FINAL contributes
		// nothing to this aggregate, in either direction. It already
		// published its honest partial used_bytes above; what it must
		// not do is answer the question this gauge asks, because
		// status.exceedsRequest is then computed from usage that is
		// partial (a walk that has reached only part of the tree) or
		// stale (a snapshot from before whatever knocked the volume out
		// of Ready), and can read either way while the volume genuinely
		// exceeds.
		if volume.Status.RetainedAt != nil {
			retained++
		}
		// orphaned is counted here for the same reason retained is:
		// an Orphaned volume is excluded by UsageFromStatus below, and
		// the count keys on the field, not the phase.
		if volume.Status.OrphanedAt != nil {
			orphaned++
		}
		if !enforcement.UsageFromStatus(volume).Complete {
			continue
		}
		if volume.Status.ExceedsRequest {
			exceeding++
		}
	}

	ch <- prometheus.MustNewConstMetric(exceedingRequestTotalDesc, prometheus.GaugeValue, exceeding)
	ch <- prometheus.MustNewConstMetric(retainedTotalDesc, prometheus.GaugeValue, retained)
	ch <- prometheus.MustNewConstMetric(orphanedTotalDesc, prometheus.GaugeValue, orphaned)

	var nodes v1alpha1.LocalVolumeNodeList
	if err := c.Reader.List(context.Background(), &nodes); err != nil {
		ch <- prometheus.NewInvalidMetric(nodeCapacityBytesDesc, fmt.Errorf("listing LocalVolumeNodes: %w", err))
	} else {
		for i := range nodes.Items {
			lvn := &nodes.Items[i]
			s := lvn.Status
			ch <- prometheus.MustNewConstMetric(nodeCapacityBytesDesc, prometheus.GaugeValue, float64(s.CapacityBytes), lvn.Name)
			ch <- prometheus.MustNewConstMetric(nodeAllocatedBytesDesc, prometheus.GaugeValue, float64(s.AllocatedBytes), lvn.Name)
			ch <- prometheus.MustNewConstMetric(nodeUsedBytesDesc, prometheus.GaugeValue, float64(s.UsedBytes), lvn.Name)
			ch <- prometheus.MustNewConstMetric(nodeInodesTotalDesc, prometheus.GaugeValue, float64(s.InodesTotal), lvn.Name)
			ch <- prometheus.MustNewConstMetric(nodeInodesAllocatedDesc, prometheus.GaugeValue, float64(s.InodesAllocated), lvn.Name)
			for _, pool := range s.Pools {
				// A faulted pool publishes zeros for every filesystem
				// figure; a zero series would read as a full
				// filesystem to an alert on available_bytes, so it is
				// omitted, exactly as exhaustion.PoolFullness declines
				// to evaluate it.
				if pool.TotalBytes == 0 || pool.InodesTotal == 0 {
					continue
				}
				ch <- prometheus.MustNewConstMetric(poolFilesystemTotalBytesDesc, prometheus.GaugeValue, float64(pool.TotalBytes), lvn.Name, pool.Name)
				ch <- prometheus.MustNewConstMetric(poolFilesystemAvailableBytesDesc, prometheus.GaugeValue, float64(pool.FilesystemAvailBytes), lvn.Name, pool.Name)
				ch <- prometheus.MustNewConstMetric(poolFilesystemInodesTotalDesc, prometheus.GaugeValue, float64(pool.InodesTotal), lvn.Name, pool.Name)
				ch <- prometheus.MustNewConstMetric(poolFilesystemInodesFreeDesc, prometheus.GaugeValue, float64(pool.InodesFree), lvn.Name, pool.Name)
			}
		}
	}

	var nodeList corev1.NodeList
	if err := c.Reader.List(context.Background(), &nodeList); err != nil {
		ch <- prometheus.NewInvalidMetric(nodeOutOfSpaceDesc, fmt.Errorf("listing Nodes: %w", err))
	} else {
		for i := range nodeList.Items {
			if taint := exhaustion.OurTaint(&nodeList.Items[i]); taint != nil {
				ch <- prometheus.MustNewConstMetric(nodeOutOfSpaceDesc, prometheus.GaugeValue, 1, nodeList.Items[i].Name, string(taint.Effect))
			}
		}
	}
}
