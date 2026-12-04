// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"strings"
	"sync"
	"time"
)

// HeldLevel is the highest threshold at or below percent, or 0 when
// none is -- "at or above" is the rule on every threshold,
// the list need not be sorted, and an empty list holds nothing.
func HeldLevel(thresholds []int32, percent int32) int32 {
	var held int32
	for _, threshold := range thresholds {
		if percent >= threshold && threshold > held {
			held = threshold
		}
	}
	return held
}

// Change is what one observation of a level means for events.
type Change int

const (
	// ChangeNone: nothing to emit.
	ChangeNone Change = iota
	// ChangeRose: the held level rose (from 0 or from a lower level);
	// emit the Warning naming the new level.
	ChangeRose
	// ChangeFell: the held level fell (to a lower level or to 0); emit
	// the Normal recovery.
	ChangeFell
	// ChangeReemit: the same level has been held for ReemitInterval since
	// it was last announced; emit the Warning again.
	ChangeReemit
)

func (c Change) String() string {
	switch c {
	case ChangeRose:
		return "Rose"
	case ChangeFell:
		return "Fell"
	case ChangeReemit:
		return "Reemit"
	}
	return "None"
}

type held struct {
	level    int32
	lastEmit time.Time
}

// Tracker is the leader's in-memory edge state: the held
// level and its last announcement per key. Keys are "<uid>/<axis>" for
// volumes and "<node>/<pool>/<axis>" for pools.
type Tracker struct {
	mu   sync.Mutex
	held map[string]held
}

func NewTracker() *Tracker {
	return &Tracker{held: map[string]held{}}
}

// Observe records level for key at now and says what to emit. The
// previous level is returned for the message ("was at 95, now 90").
func (t *Tracker) Observe(key string, level int32, now time.Time) (Change, int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held == nil {
		t.held = map[string]held{}
	}
	prev, seen := t.held[key]
	switch {
	case level > prev.level:
		t.held[key] = held{level: level, lastEmit: now}
		return ChangeRose, prev.level
	case level < prev.level:
		t.held[key] = held{level: level, lastEmit: now}
		return ChangeFell, prev.level
	case level > 0 && now.Sub(prev.lastEmit) >= ReemitInterval:
		t.held[key] = held{level: level, lastEmit: now}
		return ChangeReemit, prev.level
	}
	if !seen {
		t.held[key] = held{level: level}
	}
	return ChangeNone, prev.level
}

// ForgetExcept drops every key under prefix whose POOL is not in keep.
// A pool key is laid out "pool/<node>/<pool>/<axis>", so under the
// prefix "pool/<node>/" the segment up to the next "/" is the pool
// name, and keep is the set of pools the pass gave a verdict.
func (t *Tracker) ForgetExcept(prefix string, keep map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.held {
		rest, under := strings.CutPrefix(key, prefix)
		if !under {
			continue
		}
		pool, _, wellFormed := strings.Cut(rest, "/")
		if !wellFormed {
			continue
		}
		if !keep[pool] {
			delete(t.held, key)
		}
	}
}

// Forget drops every key with the prefix -- a node or a volume that is
// gone.
func (t *Tracker) Forget(prefix string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.held {
		if strings.HasPrefix(key, prefix) {
			delete(t.held, key)
		}
	}
}
