// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// capacityCriticalCondition renders the CapacityCritical for a
// pass where pools WERE inspected: True while any evaluated pool's
// filesystem is at or above THAT pool's highWaterPercent on either
// axis, naming each such pool; False otherwise. Stateless -- the taint,
// written by the controller from the same figures, carries the
// hysteresis and the dwell.
func capacityCriticalCondition(
	pools []v1alpha1.LocalVolumePool, statuses []v1alpha1.PoolStatus,
) metav1.Condition {
	byName := make(map[string]*v1alpha1.LocalVolumePool, len(pools))
	for i := range pools {
		byName[pools[i].Name] = &pools[i]
	}
	var over []string
	for _, status := range statuses {
		fullness, ok := exhaustion.PoolFullness(status)
		if !ok {
			continue
		}
		percent, axis := fullness.Max()
		if percent >= exhaustion.PolicyFor(byName[status.Name]).HighWaterPercent {
			over = append(over, fmt.Sprintf("pool %q at %d%% (%s)", status.Name, percent, axis))
		}
	}
	if len(over) == 0 {
		return metav1.Condition{
			Type: ConditionCapacityCritical, Status: metav1.ConditionFalse, Reason: ReasonBelowHighWater,
			Message: "every inspected pool is below its high water mark",
		}
	}
	return metav1.Condition{
		Type: ConditionCapacityCritical, Status: metav1.ConditionTrue, Reason: ReasonAboveHighWater,
		Message: strings.Join(over, "; ") + " — at or above highWaterPercent; see https://localvolume.k8s.maxf.dev/docs/runbooks/exhaustion/",
	}
}

// capacityCriticalConditionUnknown is the condition for the three
// observe() paths raised before any pool is inspected -- the same paths
// and the same argument as inodeCapacityConditionUnknown.
func capacityCriticalConditionUnknown() metav1.Condition {
	return metav1.Condition{
		Type: ConditionCapacityCritical, Status: metav1.ConditionUnknown, Reason: ReasonNotEvaluated,
		Message: "no filesystem was inspected before this fault was reported",
	}
}
