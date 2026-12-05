// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/display"
	policy "github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// The seven event messages, one line each. Every sentence
// names the mechanism doing the work.

func volumeMessage(lv *v1alpha1.LocalVolume, node, axis string, percent, level int32) string {
	var used, rating string
	switch axis {
	case policy.AxisInodes:
		used = fmt.Sprintf("%d inodes used", lv.Status.InodesUsed)
		rating = fmt.Sprintf("%d", lv.Status.InodeLimit)
	default:
		used = display.Bytes(lv.Status.UsedBytes) + " used"
		rating = display.Bytes(lv.Spec.RequestedBytes)
	}
	noun := "limit"
	tail := "quotaMode Enforce — writes fail with ENOSPC at 100%"
	if lv.Spec.QuotaMode == v1alpha1.QuotaModeAccount {
		noun = "request"
		tail = "quotaMode Account — not enforced; enforcement will be refused until the request covers usage (https://localvolume.k8s.maxf.dev/docs/runbooks/migration/)"
	}
	return fmt.Sprintf("volume %s is at %d%% of its %s %s on %s (%s; threshold %d); node %s, pool %s; %s",
		lv.Name, percent, rating, noun, axis, used, level, node, lv.Spec.PoolName, tail)
}

func volumeRecoveredMessage(lv *v1alpha1.LocalVolume, node, axis string, percent, from int32) string {
	return fmt.Sprintf("volume %s is back at %d%% on %s, below the %d%% threshold it held; node %s, pool %s",
		lv.Name, percent, axis, from, node, lv.Spec.PoolName)
}

func poolMessage(node string, v policy.PoolVerdict, status v1alpha1.PoolStatus, axis string, percent, level int32, report policy.Report) string {
	var figures string
	switch axis {
	case policy.AxisInodes:
		figures = fmt.Sprintf("%d of %d inodes used, %d free", status.InodesTotal-status.InodesFree, status.InodesTotal, status.InodesFree)
	default:
		figures = fmt.Sprintf("%s of %s used, %s free", display.Bytes(status.TotalBytes-status.FilesystemAvailBytes),
			display.Bytes(status.TotalBytes), display.Bytes(status.FilesystemAvailBytes))
	}
	return fmt.Sprintf("pool %s at %d%% (%s) on %s: %s (threshold %d); %s",
		v.Name, percent, axis, node, figures, level, report.Render())
}

func poolRecoveredMessage(node string, v policy.PoolVerdict, axis string, percent, from int32) string {
	return fmt.Sprintf("pool %s is back at %d%% (%s) on %s, below the %d%% threshold it held", v.Name, percent, axis, node, from)
}

func taintAppliedMessage(node string, d policy.TaintDecision, report policy.Report) string {
	verb := "applied"
	if d.Action == policy.TaintReplace {
		verb = "changed to"
	}
	return fmt.Sprintf("taint %s=%s:%s %s on %s: pool %s at %d%% (%s), at or above its highWaterPercent; %s",
		policy.TaintKey, d.Taint.Value, d.Taint.Effect, verb, node, d.Pool, d.Percent, d.Axis, report.Render())
}

func taintRemovedMessage(node string, d policy.TaintDecision, current *corev1.Taint) string {
	since := "unknown"
	if current != nil && current.TimeAdded != nil {
		since = current.TimeAdded.UTC().Format("2006-01-02T15:04:05Z")
	}
	reason := "every pool that can taint is at or below its lowWaterPercent and the dwell has elapsed"
	if d.Unclaimed {
		reason = "no pool with an outOfSpacePolicy other than Disabled selects the node"
	}
	return fmt.Sprintf("taint %s removed from %s: %s; it stood since %s", policy.TaintKey, node, reason, since)
}
