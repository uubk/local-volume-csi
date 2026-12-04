// SPDX-License-Identifier: Apache-2.0

package exhaustion

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion/exhaustiontest"
)

func pvWithReclaim(name string, policy corev1.PersistentVolumeReclaimPolicy, claim *v1alpha1.ClaimRef) *corev1.PersistentVolume {
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeReclaimPolicy: policy}}
	if claim != nil {
		pv.Spec.ClaimRef = &corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: claim.Namespace, Name: claim.Name, UID: "u"}
	}
	return pv
}

func TestRankConsumers(t *testing.T) {
	big := exhaustiontest.ReadyVolume("big", "default", 400<<30, 400<<30)
	small := exhaustiontest.ReadyVolume("small", "default", 10<<30, 1<<30)
	adopted := exhaustiontest.WithProvenance(exhaustiontest.ReadyVolume("adopted", "default", 200<<30, 200<<30), v1alpha1.ProvenanceAdopted)
	retained := exhaustiontest.WithRetained(exhaustiontest.ReadyVolume("retained-z", "default", 300<<30, 300<<30))
	retainedSmall := exhaustiontest.WithRetained(exhaustiontest.ReadyVolume("retained-small", "default", 5<<30, 2<<30))
	noPV := exhaustiontest.ReadyVolume("nopv", "default", 50<<30, 50<<30)
	noClaim := exhaustiontest.ReadyVolume("noclaim", "default", 60<<30, 60<<30)
	noClaim.Spec.Claim = nil
	pvs := map[string]*corev1.PersistentVolume{
		"big":            pvWithReclaim("big", corev1.PersistentVolumeReclaimDelete, big.Spec.Claim),
		"small":          pvWithReclaim("small", corev1.PersistentVolumeReclaimDelete, small.Spec.Claim),
		"adopted":        pvWithReclaim("adopted", corev1.PersistentVolumeReclaimRetain, adopted.Spec.Claim),
		"retained-z":     pvWithReclaim("retained-z", corev1.PersistentVolumeReclaimRetain, nil),
		"retained-small": pvWithReclaim("retained-small", corev1.PersistentVolumeReclaimRetain, nil),
		"noclaim":        pvWithReclaim("noclaim", corev1.PersistentVolumeReclaimDelete, &v1alpha1.ClaimRef{Namespace: "ns", Name: "from-pv"}),
	}
	report := RankConsumers([]*v1alpha1.LocalVolume{small, big, noPV, adopted, retainedSmall, retained, noClaim}, pvs, 5)

	got := make([]string, 0, len(report.Consumers))
	for _, c := range report.Consumers {
		got = append(got, c.Name)
	}
	want := "retained-z,retained-small,big,adopted,noclaim"
	if strings.Join(got, ",") != want {
		t.Fatalf("order = %v, want %s (catches: sorting by size alone -- RETAINED comes first; "+
			"or sorting retained by name rather than size within)", got, want)
	}
	byName := map[string]Consumer{}
	for _, c := range report.Consumers {
		byName[c.Name] = c
	}
	if c := byName["retained-z"]; !c.Retained || c.Claim != "team-a/data-retained-z" || c.ReclaimPolicy != "Retain" {
		t.Errorf("retained = %+v, want Retained with the FORMER claim and reclaim Retain", c)
	}
	if c := byName["adopted"]; c.Provenance != v1alpha1.ProvenanceAdopted || c.ReclaimPolicy != "Retain" {
		t.Errorf("adopted = %+v, want provenance Adopted and reclaim Retain", c)
	}
	if c := byName["noclaim"]; c.Claim != "ns/from-pv" {
		t.Errorf("noclaim.Claim = %q, want the PV's claimRef as the fallback", c.Claim)
	}
	if report.RetainedBytes != 302<<30 || report.RetainedCount != 2 {
		t.Errorf("retained total = %d bytes / %d volumes, want 302GiB / 2 -- counted over EVERY retained "+
			"volume, not only the listed ones", report.RetainedBytes, report.RetainedCount)
	}
	if len(report.Consumers) != 5 {
		t.Errorf("len = %d, want the limit 5", len(report.Consumers))
	}

	// A volume with no PV reads "unknown" and is still ranked.
	full := RankConsumers([]*v1alpha1.LocalVolume{noPV}, pvs, 5)
	if len(full.Consumers) != 1 || full.Consumers[0].ReclaimPolicy != "unknown" {
		t.Errorf("no-PV consumer = %+v, want ReclaimPolicy unknown (catches: dropping a volume whose PV "+
			"is unreadable, which is the lv-preflight Forbidden case)", full.Consumers)
	}
}

func TestPodHints(t *testing.T) {
	consumers := []Consumer{{Name: "big", Claim: "team-a/data-big"}, {Name: "x", Claim: "team-b/data-x"}}
	pod := func(ns, name string, phase corev1.PodPhase, claim string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Spec: corev1.PodSpec{NodeName: "n", Volumes: []corev1.Volume{{Name: "d",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}},
			Status: corev1.PodStatus{Phase: phase}}
	}
	pods := []corev1.Pod{
		pod("team-a", "job-done", corev1.PodSucceeded, "data-big"),
		pod("team-a", "job-failed", corev1.PodFailed, "data-big"),
		pod("team-a", "live", corev1.PodRunning, "data-big"),
		pod("team-b", "done-elsewhere", corev1.PodSucceeded, "other"),
		pod("team-c", "wrong-ns", corev1.PodSucceeded, "data-big"),
	}
	hints := PodHints(pods, consumers)
	if len(hints) != 2 {
		t.Fatalf("hints = %v, want exactly the two terminal pods referencing team-a/data-big (catches: "+
			"naming a Running pod; matching the claim name without its namespace -- team-c/wrong-ns)", hints)
	}
	for _, h := range hints {
		if !strings.Contains(h, "team-a/data-big") || !strings.Contains(h, "hold its deletion") {
			t.Errorf("hint %q must name the claim and say the pod holds its deletion", h)
		}
	}
}

func TestReportRender(t *testing.T) {
	r := Report{
		Consumers: []Consumer{
			{Name: "pvc-r", Claim: "ns/r", UsedBytes: 300 << 30, ReclaimPolicy: "Retain", Provenance: v1alpha1.ProvenanceNative, Phase: v1alpha1.VolumePhaseRetained, Retained: true},
			{Name: "pvc-a", Claim: "ns/a", UsedBytes: 400 << 30, ReclaimPolicy: "Delete", Provenance: v1alpha1.ProvenanceAdopted, Phase: v1alpha1.VolumePhaseReady},
			{Name: "pvc-f", Claim: "ns/f", UsedBytes: 10 << 30, ReclaimPolicy: "Delete", Provenance: v1alpha1.ProvenanceNative, Phase: v1alpha1.VolumePhaseFailed},
		},
		RetainedBytes: 300 << 30, RetainedCount: 1,
		Hints: []string{"pod ns/job (Succeeded) still references claim ns/a and will hold its deletion"},
	}
	got := r.Render()
	for _, want := range []string{
		"pvc-r 300Gi (RETAINED, formerClaim ns/r, reclaimPolicy Retain",
		"deleting the PVC frees nothing; delete the LocalVolume",
		"https://localvolume.k8s.maxf.dev/docs/runbooks/retained-volumes/",
		"pvc-a 400Gi (claim ns/a, reclaimPolicy Delete, ADOPTED",
		"migrated data",
		"pvc-f 10Gi (claim ns/f, reclaimPolicy Delete, phase Failed",
		"pod ns/job (Succeeded)",
		"300Gi held by 1 retained volume",
		"https://localvolume.k8s.maxf.dev/docs/runbooks/exhaustion/",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Render() lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\n") {
		t.Errorf("Render() must be ONE line (an event message); got newlines:\n%s", got)
	}
	for _, row := range strings.Split(got, "; ") {
		if strings.HasPrefix(row, "pvc-a ") && strings.Contains(row, "phase ") {
			t.Errorf("the Ready row must not carry a phase clause:\n%s", got)
		}
	}

	// A newline embedded in a claim or a hint must not survive into the
	// one-line render (our CRD's ClaimRef has MinLength only, and a hint
	// is caller-supplied text).
	rNewline := Report{
		Consumers: []Consumer{
			{Name: "pvc-n", Claim: "ns/evil\nname", UsedBytes: 1 << 30, ReclaimPolicy: "Delete", Phase: v1alpha1.VolumePhaseReady},
		},
		Hints: []string{"a hint\nwith an embedded newline"},
	}
	gotNewline := rNewline.Render()
	if strings.Contains(gotNewline, "\n") {
		t.Errorf("Render() must strip embedded newlines:\n%q", gotNewline)
	}
	if !strings.Contains(gotNewline, "ns/evil name") {
		t.Errorf("Render() = %q, want the claim's embedded newline replaced with a space (\"ns/evil name\")", gotNewline)
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 1023: "1023", 1 << 10: "1Ki", 3 << 20: "3Mi", 250 << 20: "250Mi", 7700 << 20: "7.5Gi", 400 << 30: "400Gi", 2 << 40: "2Ti"} {
		if got := HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
