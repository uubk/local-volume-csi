// SPDX-License-Identifier: Apache-2.0

// Package exhaustion decides what a pool's filesystem fullness means: the
// hysteresis-and-dwell out-of-space taint decision, and the top-consumers
// report. The node agent, separately, MEASURES (it publishes every statfs
// figure to LocalVolumeNode.status and writes one condition,
// CapacityCritical); internal/controller/exhaustion applies this
// package's decisions -- writing the taint and the cluster-autoscaler
// scale-down annotation, and emitting the event series.
package exhaustion
