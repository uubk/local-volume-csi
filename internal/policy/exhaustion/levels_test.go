// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"testing"
	"time"
)

func TestHeldLevel(t *testing.T) {
	thresholds := []int32{75, 90, 95, 100}
	cases := []struct {
		percent int32
		want    int32
		catches string
	}{
		{74, 0, "a >= written as >"},
		{75, 75, "a > written as >= -- 'at or above' is the rule"},
		{89, 75, "returning the FIRST threshold crossed rather than the highest"},
		{96, 95, "returning 100 for anything above 95"},
		{100, 100, "an off-by-one at the top"},
		{4700, 100, "a clamp that reads an Account volume's 4700% as 0"},
	}
	for _, tc := range cases {
		if got := HeldLevel(thresholds, tc.percent); got != tc.want {
			t.Errorf("HeldLevel(%v, %d) = %d, want %d (catches: %s)", thresholds, tc.percent, got, tc.want, tc.catches)
		}
	}
	if got := HeldLevel([]int32{}, 99); got != 0 {
		t.Errorf("HeldLevel([], 99) = %d, want 0: an empty list means no events on this axis", got)
	}
	// Unsorted input: the CRD does not sort the list and an operator may
	// write {95, 75, 90}.
	if got := HeldLevel([]int32{95, 75, 90}, 92); got != 90 {
		t.Errorf("HeldLevel(unsorted, 92) = %d, want 90 (catches: assuming a sorted list)", got)
	}
}

func TestTrackerEdgesAndReemits(t *testing.T) {
	t0 := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	tr := NewTracker()

	step := func(level int32, at time.Time, want Change, wantPrev int32, catches string) {
		t.Helper()
		got, prev := tr.Observe("k", level, at)
		if got != want || prev != wantPrev {
			t.Fatalf("Observe(level=%d, +%s) = %v/prev %d, want %v/prev %d (catches: %s)",
				level, at.Sub(t0), got, prev, want, wantPrev, catches)
		}
	}
	step(0, t0, ChangeNone, 0, "emitting a recovery for a key never held (restart with nothing held)")
	step(75, t0.Add(time.Minute), ChangeRose, 0, "missing the first crossing")
	step(75, t0.Add(2*time.Minute), ChangeNone, 75, "emitting every poll -- the flood the interval forbids")
	step(95, t0.Add(3*time.Minute), ChangeRose, 75, "a rise to a higher level not announced")
	step(95, t0.Add(3*time.Minute+29*time.Minute), ChangeNone, 95, "re-emitting before the interval")
	step(95, t0.Add(3*time.Minute+31*time.Minute), ChangeReemit, 95, "never re-emitting -- the event ages out at the 1h TTL")
	step(95, t0.Add(3*time.Minute+31*time.Minute+time.Minute), ChangeNone, 95, "re-emitting on every poll after the first re-emit (lastEmit not advanced)")
	step(90, t0.Add(40*time.Minute), ChangeFell, 95, "a fall to a lower NON-ZERO level not announced")
	step(0, t0.Add(41*time.Minute), ChangeFell, 90, "a fall to zero not announced")
	step(0, t0.Add(42*time.Minute), ChangeNone, 0, "announcing recovery twice")
}

func TestTrackerFirstObservationOfAHeldLevelRisesOnce(t *testing.T) {
	// After a restart the map is empty, so a held level is
	// announced ONCE on the first pass, and not again within the interval.
	tr := NewTracker()
	t0 := time.Now()
	if got, _ := tr.Observe("k", 95, t0); got != ChangeRose {
		t.Fatalf("first observation = %v, want Rose", got)
	}
	if got, _ := tr.Observe("k", 95, t0.Add(time.Minute)); got != ChangeNone {
		t.Fatalf("second observation = %v, want None (catches: re-announcing on every pass after a restart)", got)
	}
}

func TestTrackerForgetDropsAPrefix(t *testing.T) {
	tr := NewTracker()
	t0 := time.Now()
	tr.Observe("node-a/pool/blocks", 95, t0)
	tr.Observe("node-a/pool/inodes", 75, t0)
	tr.Observe("node-b/pool/blocks", 95, t0)
	tr.Forget("node-a/")
	if got, _ := tr.Observe("node-a/pool/blocks", 95, t0.Add(time.Second)); got != ChangeRose {
		t.Errorf("after Forget, node-a's key = %v, want Rose (a fresh key)", got)
	}
	if got, _ := tr.Observe("node-b/pool/blocks", 95, t0.Add(time.Second)); got != ChangeNone {
		t.Errorf("Forget(node-a/) touched node-b's key: %v", got)
	}
}

func TestTrackerForgetExceptDropsAVanishedPool(t *testing.T) {
	tr := NewTracker()
	t0 := time.Now()
	for _, key := range []string{"pool/n/a/blocks", "pool/n/b/blocks", "pool/n/c/blocks", "pool/m/c/blocks"} {
		tr.Observe(key, 95, t0)
	}
	tr.ForgetExcept("pool/n/", map[string]bool{"a": true, "b": true})

	later := t0.Add(time.Second)
	if got, _ := tr.Observe("pool/n/c/blocks", 95, later); got != ChangeRose {
		t.Errorf("the vanished pool c's key = %v, want Rose (a fresh key) -- a tracker that keeps it stays "+
			"silent for up to ReemitInterval when the pool returns at the same level", got)
	}
	for _, key := range []string{"pool/n/a/blocks", "pool/n/b/blocks"} {
		if got, _ := tr.Observe(key, 95, later); got != ChangeNone {
			t.Errorf("ForgetExcept dropped %s, which is in keep: %v", key, got)
		}
	}
	if got, _ := tr.Observe("pool/m/c/blocks", 95, later); got != ChangeNone {
		t.Errorf("ForgetExcept(\"pool/n/\") touched node m's key for the same pool name: %v "+
			"(catches: matching the pool name anywhere in the key rather than the first segment after the prefix)", got)
	}
}
