// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
)

// Consumer is one row of the top-consumers report.
type Consumer struct {
	Name string
	// Claim is "namespace/name": formerClaim for a retained volume,
	// spec.claim otherwise, the PV's claimRef as a fallback, "-" if none.
	Claim         string
	UsedBytes     int64
	ReclaimPolicy string // the PV's, or "unknown" when the PV is absent
	Provenance    v1alpha1.Provenance
	Phase         v1alpha1.VolumePhase
	Retained      bool
}

// Report is the ranked list, the retained total over EVERY retained
// volume in the pool (not only the listed ones -- a known gap owes the
// number), and the terminal-pod hints.
type Report struct {
	Consumers     []Consumer
	RetainedBytes int64
	RetainedCount int
	Hints         []string
}

// RankConsumers ranks retained volumes first (nothing running
// uses them, so reclaiming one disrupts nothing), by usedBytes within;
// then everything else by usedBytes; the first limit entries. pvs is
// keyed by PV name, which is the LocalVolume's name.
func RankConsumers(volumes []*v1alpha1.LocalVolume, pvs map[string]*corev1.PersistentVolume, limit int) Report {
	var report Report
	all := make([]Consumer, 0, len(volumes))
	for _, lv := range volumes {
		c := Consumer{
			Name: lv.Name, UsedBytes: lv.Status.UsedBytes, Provenance: lv.Spec.Provenance,
			Phase: lv.Status.Phase, Retained: lv.Status.RetainedAt != nil, ReclaimPolicy: "unknown", Claim: "-",
		}
		pv := pvs[lv.Name]
		if pv != nil && pv.Spec.PersistentVolumeReclaimPolicy != "" {
			c.ReclaimPolicy = string(pv.Spec.PersistentVolumeReclaimPolicy)
		}
		switch {
		case c.Retained && lv.Status.FormerClaim != nil:
			c.Claim = lv.Status.FormerClaim.Namespace + "/" + lv.Status.FormerClaim.Name
		case lv.Spec.Claim != nil:
			c.Claim = lv.Spec.Claim.Namespace + "/" + lv.Spec.Claim.Name
		case pv != nil && pv.Spec.ClaimRef != nil:
			c.Claim = pv.Spec.ClaimRef.Namespace + "/" + pv.Spec.ClaimRef.Name
		}
		if c.Retained {
			report.RetainedBytes += lv.Status.UsedBytes
			report.RetainedCount++
		}
		all = append(all, c)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Retained != all[j].Retained {
			return all[i].Retained
		}
		if all[i].UsedBytes != all[j].UsedBytes {
			return all[i].UsedBytes > all[j].UsedBytes
		}
		return all[i].Name < all[j].Name
	})
	if len(all) > limit {
		all = all[:limit]
	}
	report.Consumers = all
	return report
}

// PodHints names every pod in phase Succeeded or Failed that references
// a listed consumer's claim (by namespace AND name): pvc-protection's
// podUsesPVC gates on spec.nodeName alone with no phase check (spec
// so such a pod holds the claim's deletion open -- the
// trap, converted here into the next step.
func PodHints(pods []corev1.Pod, consumers []Consumer) []string {
	claims := map[string]bool{}
	for _, c := range consumers {
		if c.Claim != "-" {
			claims[c.Claim] = true
		}
	}
	var hints []string
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim == nil {
				continue
			}
			claim := pod.Namespace + "/" + v.PersistentVolumeClaim.ClaimName
			if claims[claim] {
				hints = append(hints, fmt.Sprintf("pod %s/%s (%s) still references claim %s and will hold its deletion",
					pod.Namespace, pod.Name, pod.Status.Phase, claim))
			}
		}
	}
	return hints
}

// Render is the one-line form for an event message.
func (r Report) Render() string {
	parts := make([]string, 0, len(r.Consumers))
	for _, c := range r.Consumers {
		var b strings.Builder
		fmt.Fprintf(&b, "%s %s (", c.Name, HumanBytes(c.UsedBytes))
		if c.Retained {
			fmt.Fprintf(&b, "RETAINED, formerClaim %s, reclaimPolicy %s", c.Claim, c.ReclaimPolicy)
		} else {
			fmt.Fprintf(&b, "claim %s, reclaimPolicy %s", c.Claim, c.ReclaimPolicy)
		}
		if c.Phase != v1alpha1.VolumePhaseReady && c.Phase != v1alpha1.VolumePhaseRetained {
			fmt.Fprintf(&b, ", phase %s", c.Phase)
		}
		if c.Provenance == v1alpha1.ProvenanceAdopted {
			b.WriteString(", ADOPTED — migrated data")
		}
		if c.Retained {
			b.WriteString(" — deleting the PVC frees nothing; delete the LocalVolume, see https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/")
		} else if c.ReclaimPolicy == string(corev1.PersistentVolumeReclaimRetain) {
			b.WriteString(" — deleting the PVC frees nothing under Retain; delete the LocalVolume too")
		}
		b.WriteString(")")
		parts = append(parts, b.String())
	}
	out := "top consumers: " + strings.Join(parts, "; ")
	if len(r.Hints) > 0 {
		out += "; " + strings.Join(r.Hints, "; ")
	}
	plural := "s"
	if r.RetainedCount == 1 {
		plural = ""
	}
	out += fmt.Sprintf("; %s held by %d retained volume%s — https://localvolume.k8s.maxf.dev/docs/runbooks/exhaustion/",
		HumanBytes(r.RetainedBytes), r.RetainedCount, plural)
	// The ONE-line contract must hold even when an input carries a
	// newline: our CRD's ClaimRef has MinLength only, and a hint is
	// caller-supplied text.
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(out)
}

// HumanBytes renders a byte count the way kubectl's printer columns do
// (binary units, one decimal when it helps).
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d", n)
	}
	units := []string{"Ki", "Mi", "Gi", "Ti", "Pi"}
	value := float64(n)
	i := -1
	for value >= unit && i < len(units)-1 {
		value /= unit
		i++
	}
	if value == float64(int64(value)) {
		return fmt.Sprintf("%d%s", int64(value), units[i])
	}
	return fmt.Sprintf("%.1f%s", value, units[i])
}
