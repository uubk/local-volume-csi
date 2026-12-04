// SPDX-License-Identifier: Apache-2.0

package retained

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/internal/policy/retained/retainedtest"
)

// TestRetainedAtForPrefersThePVsPhaseTransitionTime pins both branches of
// the helper ActionMark stamps status.retainedAt from.
func TestRetainedAtForPrefersThePVsPhaseTransitionTime(t *testing.T) {
	t.Run("the apiserver recorded a transition time -- that is the release time", func(t *testing.T) {
		released := metav1.NewTime(time.Now().Add(-90 * time.Minute).Truncate(time.Second))
		pv := retainedtest.PVIn("lptt", corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain)
		pv.Status.LastPhaseTransitionTime = &released

		got := retainedAtFor(pv)

		if !got.Equal(&released) {
			t.Fatalf("retainedAtFor = %v, want the PV's lastPhaseTransitionTime %v", got, released)
		}
		// The point of the branch: a controller catching up 90 minutes
		// late must NOT stamp the time it caught up.
		if time.Since(got.Time) < time.Hour {
			t.Fatalf("retainedAtFor = %v is recent; it fell back to observation time", got)
		}
	})

	t.Run("no transition time -- the 1.27 floor, where observation time is the only time there is", func(t *testing.T) {
		pv := retainedtest.PVIn("no-lptt", corev1.VolumeReleased, corev1.PersistentVolumeReclaimRetain)
		if pv.Status.LastPhaseTransitionTime != nil {
			t.Fatalf("fixture precondition: lastPhaseTransitionTime = %v, want nil", pv.Status.LastPhaseTransitionTime)
		}
		before := metav1.Now()

		got := retainedAtFor(pv)

		after := metav1.Now()
		if got.Before(&before) || after.Before(&got) {
			t.Fatalf("retainedAtFor = %v, want an observation time within [%v, %v]", got, before, after)
		}
	})

	t.Run("no PV at all falls back rather than panicking", func(t *testing.T) {
		before := metav1.Now()

		got := retainedAtFor(nil)

		after := metav1.Now()
		if got.Before(&before) || after.Before(&got) {
			t.Fatalf("retainedAtFor(nil) = %v, want an observation time within [%v, %v]", got, before, after)
		}
	})
}
