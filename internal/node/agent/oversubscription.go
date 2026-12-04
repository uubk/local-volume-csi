// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// There are TWO surfaces for this warning: a condition on
// LocalVolumeNode and an event on the Node. Only the condition is built
// here.

// defaultInodeOversubscriptionWarnPercent matches the CRD default. It is
// applied here rather than trusted, because this also runs against pools
// created before the field existed, where it decodes as zero -- and,
// independent of that, because InodeOversubscription is exported and
// takes an arbitrary []v1alpha1.LocalVolumePool.
const defaultInodeOversubscriptionWarnPercent int32 = 100

// OversubscribedFilesystem is one filesystem whose pools' inode limits
// together cross its warn threshold.
type OversubscribedFilesystem struct {
	FilesystemID string
	Pools        []string
	Allocated    int64
	Max          int64
	WarnPercent  int32
}

// InodeOversubscription reports which of this node's filesystems are
// oversubscribed.
func InodeOversubscription(
	pools []v1alpha1.LocalVolumePool, statuses []v1alpha1.PoolStatus,
) []OversubscribedFilesystem {
	warnPercent := make(map[string]int32, len(pools))
	for _, pool := range pools {
		warnPercent[pool.Name] = pool.Spec.InodeOversubscriptionWarnPercent
	}

	type group struct {
		allocated int64
		max       int64
		percent   int32
		pools     []string
	}
	byFilesystem := map[string]*group{}
	var order []string

	for _, status := range statuses {
		// An uninspected pool has no filesystem to attribute anything to
		// and no maximum to compare against. Including it would compare
		// against zero and make every unusable pool
		// oversubscribed, stacking a spurious warning on top of the
		// Ready: False the node already reports.
		if status.FilesystemID == "" {
			continue
		}

		g, seen := byFilesystem[status.FilesystemID]
		if !seen {
			g = &group{max: status.InodesMax}
			byFilesystem[status.FilesystemID] = g
			order = append(order, status.FilesystemID)
		}
		g.allocated += status.InodesAllocated
		g.pools = append(g.pools, status.Name)

		// Normalise BEFORE comparing, not after: filtering on percent > 0
		// here and falling back to the default only once, below, at the
		// group level -- would drop a pool with an unset threshold out of
		// the minimum entirely rather than counting it at its effective
		// value of 100. A group of {unset, 300} would then take 300 as
		// its threshold instead of min(100, 300) = 100, silencing exactly
		// the warning this function's own doc comment says the minimum
		// exists to catch.
		p := warnPercent[status.Name]
		if p <= 0 {
			p = defaultInodeOversubscriptionWarnPercent
		}
		if g.percent == 0 || p < g.percent {
			g.percent = p
		}
	}

	var out []OversubscribedFilesystem
	for _, id := range order {
		g := byFilesystem[id]
		// g.percent is already normalised -- every contributing pool set
		// it to at least defaultInodeOversubscriptionWarnPercent above,
		// so this can no longer be <= 0 for any group with a member. Kept
		// as a defence-in-depth floor rather than trusting that
		// invariant silently.
		percent := g.percent
		if percent <= 0 {
			percent = defaultInodeOversubscriptionWarnPercent
		}
		if !exceedsPercent(g.allocated, g.max, percent) {
			continue
		}
		out = append(out, OversubscribedFilesystem{
			FilesystemID: id,
			Pools:        g.pools,
			Allocated:    g.allocated,
			Max:          g.max,
			WarnPercent:  percent,
		})
	}
	return out
}

// exceedsPercent reports whether allocated > limit * percent / 100.
func exceedsPercent(allocated, limit int64, percent int32) bool {
	if allocated <= 0 || limit <= 0 || percent <= 0 {
		return false
	}
	lhsHi, lhsLo := bits.Mul64(uint64(allocated), 100)
	rhsHi, rhsLo := bits.Mul64(uint64(limit), uint64(percent))
	if lhsHi != rhsHi {
		return lhsHi > rhsHi
	}
	return lhsLo > rhsLo
}

// DescribeOversubscription renders the condition message. The
// example is "Σ inode limits (812.5M) exceeds filesystem maximum (524.3M)".
func DescribeOversubscription(over []OversubscribedFilesystem) string {
	parts := make([]string, 0, len(over))
	for _, fs := range over {
		part := fmt.Sprintf("Σ inode limits (%s) exceeds filesystem maximum (%s)",
			formatCount(fs.Allocated), formatCount(fs.Max))
		if fs.WarnPercent != defaultInodeOversubscriptionWarnPercent {
			part += fmt.Sprintf(" at %d%%", fs.WarnPercent)
		}
		part += fmt.Sprintf(" on filesystem %s (pool%s %s)",
			fs.FilesystemID, plural(len(fs.Pools)), strings.Join(fs.Pools, ", "))
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// formatCount renders an inode count the way the example message
// does: 812500000 as "812.5M".
func formatCount(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}
