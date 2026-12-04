// SPDX-License-Identifier: Apache-2.0

package exhaustion

import "time"

// TaintKey is the node taint this controller owns. We
// never write node.kubernetes.io/disk-pressure: kubelet owns that key.
const TaintKey = "localvolume.k8s.maxf.dev/out-of-space"

// AnnotationScaleDownDisabled opts the Node out of Cluster Autoscaler scale-down.
const AnnotationScaleDownDisabled = "cluster-autoscaler.kubernetes.io/scale-down-disabled"

// AnnotationScaleDownDisabledBy distinguishes driver-owned protection from an operator's annotation.
const AnnotationScaleDownDisabledBy = "localvolume.k8s.maxf.dev/scale-down-protection-by"

// ScaleDownDisabledByValue is the annotation's value.
const ScaleDownDisabledByValue = "local-volume-csi"

// The seven event reasons.
const (
	// EventVolumeNearFull is the Warning on a PVC (mirrored on the
	// LocalVolume) when a volume's held level rose to a threshold below
	// 100 on either axis; re-emitted every ReemitInterval while held.
	EventVolumeNearFull = "VolumeNearFull"
	// EventVolumeFull is the same for a threshold at or above 100 -- a
	// separate word because a tenant's alert rule wants one for "you
	// are being refused".
	EventVolumeFull = "VolumeFull"
	// EventVolumeUsageRecovered is the Normal event when the held level
	// fell, including to zero.
	EventVolumeUsageRecovered = "VolumeUsageRecovered"
	// EventPoolNearFull is the Warning on the Node (mirrored on the
	// LocalVolumeNode) when a pool's held level rose; it carries the
	// top-consumers report.
	EventPoolNearFull = "PoolNearFull"
	// EventPoolUsageRecovered is its Normal counterpart.
	EventPoolUsageRecovered = "PoolUsageRecovered"
	// EventOutOfSpaceTainted is the Warning on the Node when the taint
	// is applied or its effect changes; it carries the report too.
	EventOutOfSpaceTainted = "OutOfSpaceTainted"
	// EventOutOfSpaceTaintRemoved is the Normal event when the taint
	// is removed.
	EventOutOfSpaceTaintRemoved = "OutOfSpaceTaintRemoved"
)

// ReemitInterval is how often a HELD threshold is announced again:
// Events have a one-hour default TTL, so a single 95%
// warning ages out while still being true.
const ReemitInterval = 30 * time.Minute

// TopConsumers is how many volumes the pool event names.
const TopConsumers = 5

// The two axes every percentage is measured on.
const (
	AxisBlocks = "blocks"
	AxisInodes = "inodes"
)
