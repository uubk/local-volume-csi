// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/linux/quota"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/enforcement"
	"github.com/uubk/local-volume-csi/internal/policy/exhaustion"
)

// Fixture constants, deliberately small and self-contained rather than
// imported from internal/policy/adoption's own (unexported) test helpers.
const (
	testNode     = "worker-07"
	testPoolName = "default"
	testPoolPath = "/var/lib/local-volume"
	// legacyPath mirrors upstream's real directory shape,
	// "<pvName>_<namespace>_<pvcName>", not derivable from the
	// pool root and the PV name.
	legacyPath = testPoolPath + "/pvc-legacy-0001_default_legacy-onxfs"
)

func hostnameAffinity(nodeName string) *corev1.VolumeNodeAffinity {
	return &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName}},
					},
				},
			},
		},
	}
}

// requestedPV is a legacy hostPath PV, annotated as requesting adoption,
// at the given path, affine to testNode. Every fixture PV below builds on
// it.
func requestedPV(name, path string) *corev1.PersistentVolume {
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: map[string]string{adoption.AnnotationAdopt: "true"},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:     corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			NodeAffinity: hostnameAffinity(testNode),
		},
	}
	pv.Spec.HostPath = &corev1.HostPathVolumeSource{Path: path, Type: &dirOrCreate}
	return pv
}

func oneNode() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNode,
				Labels: map[string]string{"kubernetes.io/hostname": testNode},
			},
		},
	}
}

func onePool() []v1alpha1.LocalVolumePool {
	return []v1alpha1.LocalVolumePool{
		{
			ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
			Spec:       v1alpha1.LocalVolumePoolSpec{Path: testPoolPath},
		},
	}
}

func readyStatus() map[string]*v1alpha1.LocalVolumeNode {
	return map[string]*v1alpha1.LocalVolumeNode{
		testNode: {
			ObjectMeta: metav1.ObjectMeta{Name: testNode},
			Status: v1alpha1.LocalVolumeNodeStatus{
				Conditions: []metav1.Condition{
					{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Healthy", Message: "node is healthy"},
				},
				Pools: []v1alpha1.PoolStatus{{Name: testPoolName, Path: testPoolPath}},
			},
		},
	}
}

// notReadyStatus is readyStatus() with the Ready condition flipped False
// -- the measured shape of the proxy for "this filesystem cannot back
// a quota".
func notReadyStatus() map[string]*v1alpha1.LocalVolumeNode {
	status := readyStatus()
	status[testNode].Status.Conditions[0] = metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse,
		Reason: "NotXFS", Message: "pool filesystem is ext4, not XFS",
	}
	return status
}

// TestAdoptableRowsRouteEveryVerdictThroughEvaluate is the single-implementation
// assertion. The report must not re-implement any refusal rule: a report
// that disagrees with the reconciler it predicts is worse than no
// report.
func TestAdoptableRowsRouteEveryVerdictThroughEvaluate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pv     *corev1.PersistentVolume
		nodes  []corev1.Node
		pools  []v1alpha1.LocalVolumePool
		status map[string]*v1alpha1.LocalVolumeNode
		want   adoption.Refusal // "" means adoptable

		// dropped marks the one refusal class that produces no row at
		// all. RefusalNotALocalVolume is what narrows a cluster-wide PV
		// list down to legacy local volumes, so its row is absent by
		// design rather than by omission -- and it is still enumerated
		// here, because the enumeration is the point: a class that
		// silently stopped being refused would otherwise leave no gap
		// in this table.
		dropped bool
	}{
		{
			name:   "adoptable",
			pv:     requestedPV("pvc-adoptable", legacyPath),
			nodes:  oneNode(),
			pools:  onePool(),
			status: readyStatus(),
			want:   "",
		},
		{
			name: "neither hostPath nor local",
			pv: func() *corev1.PersistentVolume {
				pv := requestedPV("pvc-nfs", "")
				pv.Spec.HostPath = nil
				pv.Spec.NFS = &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/export/legacy"}
				return pv
			}(),
			nodes:   oneNode(),
			pools:   onePool(),
			status:  readyStatus(),
			want:    adoption.RefusalNotALocalVolume,
			dropped: true,
		},
		{
			name: "affinity matches no node in this cluster",
			pv: func() *corev1.PersistentVolume {
				pv := requestedPV("pvc-ghost", legacyPath)
				pv.Spec.NodeAffinity = hostnameAffinity("ghost-node")
				return pv
			}(),
			nodes:  oneNode(),
			pools:  onePool(),
			status: readyStatus(),
			want:   adoption.RefusalNodeAffinityUnresolved,
		},
		{
			name:  "no pool's nodeSelector selects the resolved node",
			pv:    requestedPV("pvc-nopool", legacyPath),
			nodes: oneNode(),
			pools: []v1alpha1.LocalVolumePool{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
					Spec: v1alpha1.LocalVolumePoolSpec{
						Path:         testPoolPath,
						NodeSelector: map[string]string{"disk": "ssd"},
					},
				},
			},
			status: readyStatus(),
			want:   adoption.RefusalNoPoolsOnNode,
		},
		{
			name:   "source path outside every pool serving the node",
			pv:     requestedPV("pvc-outside", "/opt/local-path-provisioner/pvc-outside_default_x"),
			nodes:  oneNode(),
			pools:  onePool(),
			status: readyStatus(),
			want:   adoption.RefusalPathOutsideEveryPool,
		},
		{
			name:   "containing pool is not serving the node",
			pv:     requestedPV("pvc-notserving", legacyPath),
			nodes:  oneNode(),
			pools:  onePool(),
			status: notReadyStatus(),
			want:   adoption.RefusalPoolNotServing,
		},
		{
			name:  "resolved node carries no value for the pool's identity key",
			pv:    requestedPV("pvc-noidentity", legacyPath),
			nodes: oneNode(),
			pools: []v1alpha1.LocalVolumePool{
				{
					ObjectMeta: metav1.ObjectMeta{Name: testPoolName},
					Spec: v1alpha1.LocalVolumePoolSpec{
						Path:            testPoolPath,
						NodeIdentityKey: "topology.example.com/rack",
					},
				},
			},
			status: readyStatus(),
			want:   adoption.RefusalNodeIdentityUnresolved,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := buildAdoptableRows([]corev1.PersistentVolume{*tc.pv}, tc.nodes, tc.pools, tc.status, nil)
			if tc.dropped {
				if len(rows) != 0 {
					t.Fatalf("got %d rows for %s, want 0 -- this class is what keeps the "+
						"table from listing every CSI PV in the cluster", len(rows), tc.want)
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("got %d rows, want 1", len(rows))
			}
			row := rows[0]

			if tc.want == "" {
				if !row.Adoptable || row.Refusal != "" {
					t.Fatalf("want adoptable, got Adoptable=%v Refusal=%q Message=%q",
						row.Adoptable, row.Refusal, row.Message)
				}
				return
			}
			if row.Adoptable {
				t.Fatalf("want refusal %q, got adoptable", tc.want)
			}
			if row.Refusal != tc.want {
				t.Fatalf("Refusal = %q, want adoption's own constant %q -- not a literal copy",
					row.Refusal, tc.want)
			}
			if row.Message == "" {
				t.Fatalf("a refusal row must carry Evaluate's own Message, not go silent")
			}
		})
	}
}

// TestAdoptableRowsEvaluateVolumesNobodyHasRequestedYet is the
// discriminating test for the finding that `adoptable` could not
// preflight anything.
func TestAdoptableRowsEvaluateVolumesNobodyHasRequestedYet(t *testing.T) {
	status := readyStatus()
	status[testNode].Status.Pools[0].EffectiveInodeLimitPerGiB = 262144

	pv := requestedPV("pvc-unrequested", legacyPath)
	delete(pv.Annotations, adoption.AnnotationAdopt)

	rows := buildAdoptableRows([]corev1.PersistentVolume{*pv}, oneNode(), onePool(), status, nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows for a legacy PV nobody has annotated yet, want 1 -- this is the "+
			"only row `adoptable` can ever show a human, since the reconciler consumes the "+
			"annotation within seconds of it being set", len(rows))
	}

	row := rows[0]
	if row.State != stateNotRequested {
		t.Errorf("State = %q, want %q", row.State, stateNotRequested)
	}
	if !row.Adoptable {
		t.Fatalf("the row is not Adoptable (%s: %s); the PV differs from the adoptable "+
			"fixture only in the annotation, which Evaluate does not read", row.Refusal, row.Message)
	}
	// The pre-adoption answer itself, not merely a row: the
	// "the resolved nodeID, and the inode rating the volume WOULD
	// receive".
	if row.NodeID != testNode {
		t.Errorf("NodeID = %q, want %q", row.NodeID, testNode)
	}
	if row.InodeRating == 0 {
		t.Error("InodeRating = 0; an unrequested PV must still be told what rating it would get")
	}
}

// TestAdoptableRowsDropVolumesThatAreNotLocalAtAll is the counterweight:
// evaluating every PV must not turn the table into a listing of the
// cluster's PersistentVolumes. Every CSI PV -- including this driver's
// own -- carries neither spec.hostPath nor spec.local, and there is
// nothing to say about them.
func TestAdoptableRowsDropVolumesThatAreNotLocalAtAll(t *testing.T) {
	nfs := requestedPV("pvc-nfs", "")
	nfs.Spec.HostPath = nil
	nfs.Spec.NFS = &corev1.NFSVolumeSource{Server: "nfs.example.com", Path: "/export/legacy"}

	csi := requestedPV("pvc-csi", "")
	csi.Spec.HostPath = nil
	csi.Spec.CSI = &corev1.CSIPersistentVolumeSource{
		Driver: "localvolume.k8s.maxf.dev", VolumeHandle: "pvc-csi",
	}

	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{*nfs, *csi}, oneNode(), onePool(), readyStatus(), nil)
	if len(rows) != 0 {
		t.Fatalf("got %d rows for PVs that are not local volumes at all, want 0: %+v", len(rows), rows)
	}
}

// TestAdoptableRowsTolerateUnpopulatedVerdictFields is the fields half of
// the interface contract: Verdict.Pool is nil before containment
// succeeds, and Verdict.NodeName is unset on the earliest refusals. The
// row builder must render something an operator can read, never Go's
// "<nil>".
func TestAdoptableRowsTolerateUnpopulatedVerdictFields(t *testing.T) {
	pv := requestedPV("pvc-nowhere", legacyPath)
	pv.Spec.NodeAffinity = hostnameAffinity("worker-does-not-exist")

	rows := buildAdoptableRows([]corev1.PersistentVolume{*pv}, oneNode(), onePool(), readyStatus(), nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].Refusal != adoption.RefusalNodeAffinityUnresolved {
		t.Fatalf("Refusal = %q, want %q -- the fixture no longer produces the refusal whose "+
			"unpopulated fields this test exists to render",
			rows[0].Refusal, adoption.RefusalNodeAffinityUnresolved)
	}

	var buf bytes.Buffer
	renderAdoptable(&buf, rows)
	if strings.Contains(buf.String(), "<nil>") {
		t.Fatalf("rendered table leaks a Go nil rather than tolerating an unpopulated field:\n%s", buf.String())
	}
}

// TestAdoptableRowsReportTheInodeRatingItWouldReceive covers the other requirement
// for an adoptable row: the resolved nodeID, and the inode rating the volume WOULD
// receive. The fixture reproduces the worked example's 262144 so the rendered row
// and that example can be compared directly.
func TestAdoptableRowsReportTheInodeRatingItWouldReceive(t *testing.T) {
	status := readyStatus()
	status[testNode].Status.Pools[0].EffectiveInodeLimitPerGiB = 262144

	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{*requestedPV("pvc-a", legacyPath)},
		oneNode(), onePool(), status, nil,
	)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	row := rows[0]
	if !row.Adoptable {
		t.Fatalf("want adoptable, got refusal %q: %s", row.Refusal, row.Message)
	}

	// requestedPV sets a 1Gi capacity; DeriveInodeLimit(1Gi, 262144, 0)
	// = ceil(262144 * 1) = 262144, clamped against the default minimum
	// (8192) which does not bind here.
	wantRating := int64(quota.DeriveInodeLimit(1<<30, 262144, 0))
	if wantRating != 262144 {
		t.Fatalf("test fixture bug: wantRating = %d, want 262144", wantRating)
	}
	if row.InodeRating != wantRating {
		t.Fatalf("InodeRating = %d, want %d (quota.DeriveInodeLimit against the node's own "+
			"published EffectiveInodeLimitPerGiB -- the same formula provisioning itself uses)",
			row.InodeRating, wantRating)
	}
	if row.NodeID != testNode {
		t.Fatalf("NodeID = %q, want %q", row.NodeID, testNode)
	}

	text := verdictText(row)
	if !strings.Contains(text, "inode rating 262144") {
		t.Fatalf("verdict text %q does not carry the inode rating", text)
	}
	if !strings.Contains(text, "nodeID "+testNode) {
		t.Fatalf("verdict text %q does not carry the resolved nodeID", text)
	}
}

// TestAdoptableRowsCarryNoRatingOnARefusal pins the other half: a
// refused PV would not actually be adopted, so there is nothing to rate
// and nothing to resolve a nodeID for.
func TestAdoptableRowsCarryNoRatingOnARefusal(t *testing.T) {
	pv := requestedPV("pvc-outside", "/opt/local-path-provisioner/pvc-outside_default_x")

	rows := buildAdoptableRows([]corev1.PersistentVolume{*pv}, oneNode(), onePool(), readyStatus(), nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].InodeRating != 0 || rows[0].NodeID != "" {
		t.Fatalf("a refused row must carry no rating or nodeID, got InodeRating=%d NodeID=%q",
			rows[0].InodeRating, rows[0].NodeID)
	}
}

// TestAdoptableRowsMarkAlreadyAdoptedRowsDistinctly fixes the
// standing-backlog defect: the reconciler's own gate
// (internal/controller/adoption/reconciler.go) is `!Requested || AlreadyAdopted ->
// skip`, and it adds AnnotationAdoptedAt but never removes
// AnnotationAdopt -- so a PV stays Requested FOREVER after a successful
// adoption while also carrying adopted-at. Excluding such a PV would
// throw away the confirmation signal an operator scanning a burn-down
// wants; this instead pins that the row SURVIVES but reads "Adopted",
// never a bare "Adoptable" that would misreport a volume the system has
// already finished with as still pending (its own failure mode:
// "a report that disagrees with the thing it predicts").
func TestAdoptableRowsMarkAlreadyAdoptedRowsDistinctly(t *testing.T) {
	pv := requestedPV("pvc-done", legacyPath)
	pv.Annotations[adoption.AnnotationAdoptedAt] = "2026-08-30T12:00:00Z"

	rows := buildAdoptableRows([]corev1.PersistentVolume{*pv}, oneNode(), onePool(), readyStatus(), nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1 -- an already-adopted PV must still appear, not be excluded", len(rows))
	}
	row := rows[0]

	if !row.AlreadyAdopted {
		t.Fatalf("AlreadyAdopted = false, want true")
	}
	if row.AdoptedAt != "2026-08-30T12:00:00Z" {
		t.Fatalf("AdoptedAt = %q, want the annotation's own value", row.AdoptedAt)
	}
	if row.InodeRating != 0 || row.NodeID != "" {
		t.Fatalf("an already-adopted row must carry no hypothetical rating or nodeID "+
			"(the real ones live on the LocalVolume, see `status`), got InodeRating=%d NodeID=%q",
			row.InodeRating, row.NodeID)
	}

	text := verdictText(row)
	if strings.Contains(text, "Adoptable") {
		t.Fatalf("verdict text %q for an already-adopted row must not read as still-pending "+
			"(bare \"Adoptable\")", text)
	}
	if !strings.Contains(text, "Adopted") || !strings.Contains(text, "2026-08-30T12:00:00Z") {
		t.Fatalf("verdict text %q does not name the row Adopted with its timestamp", text)
	}
}

// TestAdoptableRowsMarkAlreadyAdoptedEvenWithAnEmptyTimestamp mirrors
// adoption.AlreadyAdopted's own contract (TestAlreadyAdoptedChecksPresenceNotValue
// in internal/policy/adoption): presence of the annotation is what counts, not
// its value.
func TestAdoptableRowsMarkAlreadyAdoptedEvenWithAnEmptyTimestamp(t *testing.T) {
	pv := requestedPV("pvc-done-empty", legacyPath)
	pv.Annotations[adoption.AnnotationAdoptedAt] = ""

	rows := buildAdoptableRows([]corev1.PersistentVolume{*pv}, oneNode(), onePool(), readyStatus(), nil)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if !rows[0].AlreadyAdopted {
		t.Fatalf("AlreadyAdopted = false, want true even with an empty annotation value")
	}

	text := verdictText(rows[0])
	if !strings.HasPrefix(text, "Adopted") {
		t.Fatalf("verdict text %q does not read as Adopted", text)
	}
}

// TestRenderAdoptableShowsRatingNodeIDAndAdoptedMarker renders a small
// mixed fixture -- one still-pending adoptable PV, one already-adopted
// PV -- and pins the exact substrings an operator scanning the table
// depends on: the real, rendered output, not just the struct fields.
func TestRenderAdoptableShowsRatingNodeIDAndAdoptedMarker(t *testing.T) {
	status := readyStatus()
	status[testNode].Status.Pools[0].EffectiveInodeLimitPerGiB = 262144

	adoptedPV := requestedPV("pvc-done", legacyPath+"-done")
	adoptedPV.Annotations[adoption.AnnotationAdoptedAt] = "2026-08-30T12:00:00Z"

	untouchedPV := requestedPV("pvc-untouched", legacyPath+"-untouched")
	delete(untouchedPV.Annotations, adoption.AnnotationAdopt)

	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{
			*requestedPV("pvc-pending", legacyPath), *adoptedPV, *untouchedPV,
		},
		oneNode(), onePool(), status, nil,
	)

	var buf bytes.Buffer
	renderAdoptable(&buf, rows)
	out := buf.String()

	for _, want := range []string{"pvc-pending", "pvc-done", "pvc-untouched",
		"nodeID " + testNode, "inode rating 262144", "Adopted 2026-08-30T12:00:00Z",
		// The ADOPTION column, all three states in one render: it is
		// what separates "would work, nobody has asked" from "asked
		// for, refused" from "already done", and none of the three is
		// legible from the VERDICT cell alone.
		"ADOPTION", string(stateNotRequested), string(stateRequested), string(stateAdopted)} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered adoptable table does not contain %q; got:\n%s", want, out)
		}
	}
}

// TestFilterAdoptableRowsByNodeIsANoOpWhenUnset is the default-unchanged
// proof for the narrowing flag: an operator's existing invocation (no
// --node) must still return exactly what buildAdoptableRows produced,
// row for row -- the flag is a widening, not a replacement.
func TestFilterAdoptableRowsByNodeIsANoOpWhenUnset(t *testing.T) {
	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{
			*requestedPV("pvc-a", legacyPath),
			*requestedPV("pvc-outside", "/opt/local-path-provisioner/pvc-outside_default_x"),
		},
		oneNode(), onePool(), readyStatus(), nil,
	)

	filtered := filterAdoptableRowsByNode(rows, "")
	if len(filtered) != len(rows) {
		t.Fatalf("got %d rows with an unset --node, want %d (the unfiltered count) -- the "+
			"flag must not change default behaviour", len(filtered), len(rows))
	}
	for i := range rows {
		if filtered[i].PV != rows[i].PV {
			t.Fatalf("row %d = %q, want %q -- an unset --node must return the SAME rows in "+
				"the SAME order, not merely the same count", i, filtered[i].PV, rows[i].PV)
		}
	}
}

// TestFilterAdoptableRowsByNodeNarrowsToOneNode is the discriminating
// test for the flag itself: a two-node fixture, one PV resolving to
// each, plus one PV whose affinity resolves to no node in the cluster at
// all. Filtering on one node's name must keep only that node's row --
// dropping both the other node's row AND the unresolved row, which is
// certainly not the named node either.
func TestFilterAdoptableRowsByNodeNarrowsToOneNode(t *testing.T) {
	const otherNode = "worker-09"

	nodes := append(oneNode(), corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   otherNode,
			Labels: map[string]string{"kubernetes.io/hostname": otherNode},
		},
	})

	pvHere := requestedPV("pvc-here", legacyPath)
	pvThere := requestedPV("pvc-there", testPoolPath+"/pvc-there_default_x")
	pvThere.Spec.NodeAffinity = hostnameAffinity(otherNode)
	pvNowhere := requestedPV("pvc-nowhere", legacyPath)
	pvNowhere.Spec.NodeAffinity = hostnameAffinity("ghost-node")

	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{*pvHere, *pvThere, *pvNowhere},
		nodes, onePool(), readyStatus(), nil,
	)
	if len(rows) != 3 {
		t.Fatalf("fixture bug: got %d rows, want 3 (one per PV)", len(rows))
	}

	filtered := filterAdoptableRowsByNode(rows, testNode)
	if len(filtered) != 1 || filtered[0].PV != "pvc-here" {
		t.Fatalf("filtered rows = %+v, want exactly pvc-here (the only PV resolving to %q)",
			filtered, testNode)
	}
}

// TestAdoptableReportStatesNoByteUsage pins the honesty rule. The pre-adoption
// report must contain no bytes-used column and must carry the sentence
// explaining why, so an operator does not read its silence as "zero".
func TestAdoptableReportStatesNoByteUsage(t *testing.T) {
	rows := buildAdoptableRows(
		[]corev1.PersistentVolume{*requestedPV("pvc-a", legacyPath)},
		oneNode(), onePool(), readyStatus(), nil,
	)

	var buf bytes.Buffer
	renderAdoptable(&buf, rows)
	out := buf.String()

	header := strings.SplitN(out, "\n", 2)[0]
	for _, forbidden := range []string{"USED", "BYTES"} {
		if strings.Contains(strings.ToUpper(header), forbidden) {
			t.Fatalf("adoptable table header %q carries a byte-usage column; "+
				"bytes must not be reported before adoption", header)
		}
	}

	const wantCaveat = "Byte usage is deliberately not reported here. Before adoption a volume has no\n" +
		"project ID and therefore no quota accounting, so the only way to measure it\n" +
		"would be to walk every tree -- which this design removed on purpose. Adopt\n" +
		"into Account mode, then run `lv-preflight status`, where the kernel reports\n" +
		"usage live and for free."
	if !strings.Contains(out, wantCaveat) {
		t.Fatalf("adoptable report does not carry the byte-usage caveat verbatim; got:\n%s", out)
	}
}

// statusBaseVolume is the fixture every status test below builds on: a
// Ready, Known (nonzero ProjectID -- enforcement.UsageFromStatus's own
// gate), Complete (Phase Ready) adopted volume, so Evaluate's qualifier
// checks pass and every case turns on the NUMBERS, not the phase.
func statusBaseVolume() v1alpha1.LocalVolume {
	return v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-adopted"},
		Spec: v1alpha1.LocalVolumeSpec{
			Provenance:     v1alpha1.ProvenanceAdopted,
			QuotaMode:      v1alpha1.QuotaModeAccount,
			RequestedBytes: 10 << 30, // 10Gi
		},
		Status: v1alpha1.LocalVolumeStatus{
			Phase:      v1alpha1.VolumePhaseReady,
			ProjectID:  4242, // Known requires a nonzero project ID
			InodeLimit: 1000, // the RATING
		},
	}
}

// TestStatusReportComparesAgainstTheRequestAndTheRating pins the shared evaluator:
// the VERDICT and SHORTFALL columns come from enforcement.Evaluate,
// never a local re-derivation against spec.requestedBytes /
// status.inodeLimit -- which is what appliedQuotaBytes/appliedInodeLimit
// (both zero in Account mode, the mode every adopted volume starts in,
// zero in Account mode) would silently poison if this function compared against
// them instead.
func TestStatusReportComparesAgainstTheRequestAndTheRating(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mutate         func(*v1alpha1.LocalVolume)
		wantRefusal    enforcement.Refusal
		wantShortBytes int64
		wantShortInode int64
	}{
		{
			name: "used bytes nonzero but under the REQUEST, while appliedQuotaBytes reads zero (Account mode)",
			mutate: func(lv *v1alpha1.LocalVolume) {
				lv.Status.UsedBytes = 5 << 30 // under the 10Gi request
				lv.Status.AppliedQuotaBytes = 0
				lv.Status.InodesUsed = 100 // under the rating
				lv.Status.AppliedInodeLimit = 0
			},
			wantRefusal: enforcement.RefusalNone,
		},
		{
			name: "used bytes over the REQUEST",
			mutate: func(lv *v1alpha1.LocalVolume) {
				lv.Spec.RequestedBytes = 1 << 30 // 1Gi requested
				lv.Status.UsedBytes = 50 << 30   // 50Gi actually used
				lv.Status.AppliedQuotaBytes = 0
				lv.Status.InodesUsed = 1
				lv.Status.AppliedInodeLimit = 0
			},
			wantRefusal:    enforcement.RefusalUsageExceedsRequest,
			wantShortBytes: 49 << 30,
		},
		{
			name: "inodes used over the RATING even though appliedInodeLimit reads zero",
			mutate: func(lv *v1alpha1.LocalVolume) {
				lv.Status.UsedBytes = 1 << 30 // well under the request
				lv.Status.InodesUsed = 1500   // over the 1000 rating
				lv.Status.AppliedInodeLimit = 0
			},
			wantRefusal:    enforcement.RefusalUsageExceedsInodeRating,
			wantShortInode: 500,
		},
		{
			name: "usage under both request and rating even though the (nonzero) applied limits are lower still",
			mutate: func(lv *v1alpha1.LocalVolume) {
				lv.Status.UsedBytes = 1 << 30           // under the 10Gi request
				lv.Status.AppliedQuotaBytes = 500 << 20 // 500Mi -- lower than UsedBytes
				lv.Status.InodesUsed = 700              // under the 1000 rating
				lv.Status.AppliedInodeLimit = 500       // lower than InodesUsed
			},
			wantRefusal: enforcement.RefusalNone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lv := statusBaseVolume()
			tc.mutate(&lv)

			rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, nil, true, nil, true)
			if len(rows) != 1 {
				t.Fatalf("got %d rows, want 1", len(rows))
			}
			if rows[0].Refusal != tc.wantRefusal {
				t.Fatalf("Refusal = %q, want %q -- compare against spec.requestedBytes/"+
					"status.inodeLimit, never status.appliedQuotaBytes/status.appliedInodeLimit",
					rows[0].Refusal, tc.wantRefusal)
			}
			if rows[0].ShortfallBytes != tc.wantShortBytes {
				t.Fatalf("ShortfallBytes = %d, want %d", rows[0].ShortfallBytes, tc.wantShortBytes)
			}
			if rows[0].ShortfallInodes != tc.wantShortInode {
				t.Fatalf("ShortfallInodes = %d, want %d", rows[0].ShortfallInodes, tc.wantShortInode)
			}
		})
	}
}

// Usage equal to both limits is enforceable; only a strict excess is refused.
func TestStatusVerdictBoundaryVolumeSittingExactlyOnItsRequestIsAllowed(t *testing.T) {
	lv := statusBaseVolume()
	lv.Status.UsedBytes = lv.Spec.RequestedBytes // exactly on the byte request
	lv.Status.InodesUsed = lv.Status.InodeLimit  // exactly on the inode rating

	rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, nil, true, nil, true)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	if rows[0].Refusal != enforcement.RefusalNone {
		t.Fatalf("Refusal = %q, want %q (RefusalNone) -- a volume sitting EXACTLY on its "+
			"request/rating is legal under bhard (internal/policy/enforcement/evaluate.go), and "+
			"refusing here would make it permanently un-enforceable",
			rows[0].Refusal, enforcement.RefusalNone)
	}
}

// Below-limit usage while Stamping is incomplete, not evidence of compliance.
func TestStatusRowsRenderStampingAsIndeterminateNeverCompliant(t *testing.T) {
	lv := statusBaseVolume()
	lv.Status.Phase = v1alpha1.VolumePhaseStamping
	lv.Status.UsedBytes = 1 << 30 // well under the 10Gi request
	lv.Status.InodesUsed = 10     // well under the 1000 rating

	rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, nil, true, nil, true)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.Refusal != enforcement.RefusalUsageNotFinal {
		t.Fatalf("Refusal = %q, want %q -- a Stamping volume's usage is incomplete by "+
			"construction and must never be read as a clean pass", row.Refusal, enforcement.RefusalUsageNotFinal)
	}

	text := statusVerdictText(row.Refusal)
	if !strings.Contains(text, "Indeterminate") {
		t.Fatalf("verdict text %q does not read as indeterminate", text)
	}
	if text == "Allowed" || strings.Contains(text, "Allowed") {
		t.Fatalf("verdict text %q must never read as Allowed for a Stamping volume", text)
	}

	var buf bytes.Buffer
	renderStatus(&buf, rows)
	out := buf.String()
	if !strings.Contains(out, "Indeterminate") {
		t.Fatalf("rendered status table does not show the Stamping row as indeterminate:\n%s", out)
	}
	// The exact row line must not carry a bare "Allowed" -- a bug that
	// concatenated the wrong column, or fell back to a zero-value
	// Refusal ("" -> RefusalNone -> "Allowed"), would still leave the
	// substring "Indeterminate" elsewhere in a multi-row table.
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, lv.Name) && strings.Contains(line, "Allowed") {
			t.Fatalf("the Stamping row itself reads Allowed:\n%s", line)
		}
	}
}

// TestGrowToActualStorageClassVerdictMirrorsReconcilePVC pins each
// branch of growToActualStorageClassVerdict against
// internal/controller/grow's own reconcilePVC, branch for branch, so
// this prediction cannot diverge from what that reconciler would
// actually decide.
func TestGrowToActualStorageClassVerdictMirrorsReconcilePVC(t *testing.T) {
	claim := &v1alpha1.ClaimRef{Namespace: "tenant", Name: "data"}
	allow := true
	deny := false

	for _, tc := range []struct {
		name    string
		claim   *v1alpha1.ClaimRef
		pvcs    map[string]*corev1.PersistentVolumeClaim
		classes map[string]*storagev1.StorageClass
		// pvcsForbidden/classesForbidden default false ("the List
		// succeeded"), so every pre-existing row above needs no change
		// -- only the two degradation rows below set either.
		pvcsForbidden    bool
		classesForbidden bool
		want             string
		contain          []string
	}{
		{
			name:  "no claim at all",
			claim: nil,
			want:  "OK (no PersistentVolumeClaim to check)",
		},
		{
			// An unavailable list needs an RBAC grant; an absent PVC needs no action.
			name:          "PVCs could not be listed at all (RBAC forbids it)",
			claim:         claim,
			pvcsForbidden: true,
			contain:       []string{"Unknown", "PersistentVolumeClaims"},
		},
		{
			name:    "claim named but the PVC is gone",
			claim:   claim,
			pvcs:    map[string]*corev1.PersistentVolumeClaim{},
			contain: []string{"OK", "gone"},
		},
		{
			name:  "PVC carries no storageClassName",
			claim: claim,
			pvcs: map[string]*corev1.PersistentVolumeClaim{
				"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{}},
			},
			contain: []string{"Refused", "storageClassName"},
		},
		{
			name:  "named StorageClass does not exist",
			claim: claim,
			pvcs: map[string]*corev1.PersistentVolumeClaim{
				"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("missing")}},
			},
			classes: map[string]*storagev1.StorageClass{},
			contain: []string{"Refused", `"missing"`, "not found"},
		},
		{
			// Naming a class does not establish whether it allows expansion.
			name:  "PVC resolves but StorageClasses could not be listed at all",
			claim: claim,
			pvcs: map[string]*corev1.PersistentVolumeClaim{
				"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("slow")}},
			},
			classesForbidden: true,
			contain:          []string{"Unknown", "StorageClasses"},
		},
		{
			name:  "StorageClass exists but does not allow expansion",
			claim: claim,
			pvcs: map[string]*corev1.PersistentVolumeClaim{
				"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("slow")}},
			},
			classes: map[string]*storagev1.StorageClass{
				"slow": {ObjectMeta: metav1.ObjectMeta{Name: "slow"}, AllowVolumeExpansion: &deny},
			},
			contain: []string{"Refused", `"slow"`, "does not allow expansion"},
		},
		{
			name:  "StorageClass allows expansion",
			claim: claim,
			pvcs: map[string]*corev1.PersistentVolumeClaim{
				"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("fast")}},
			},
			classes: map[string]*storagev1.StorageClass{
				"fast": {ObjectMeta: metav1.ObjectMeta{Name: "fast"}, AllowVolumeExpansion: &allow},
			},
			want: "OK",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lv := statusBaseVolume()
			lv.Spec.Claim = tc.claim

			got := growToActualStorageClassVerdict(
				&lv, tc.pvcs, !tc.pvcsForbidden, tc.classes, !tc.classesForbidden)
			if tc.want != "" && got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			for _, want := range tc.contain {
				if !strings.Contains(got, want) {
					t.Fatalf("got %q, does not contain %q", got, want)
				}
			}
		})
	}
}

func strPtr(s string) *string { return &s }

// TestStatusRowsPopulateGrowToActualOnlyWhenExceedingInAccountMode pins
// the gating: GrowToActual is populated ONLY when Evaluate's own verdict
// already names an exceeds-refusal AND the volume is still in Account
// mode -- internal/controller/grow's reconciler does not read the PVC,
// or even wake, on any other verdict or mode (see
// growToActualStorageClassVerdict's doc comment), so predicting an
// answer there would describe a call that reconciler never makes.
func TestStatusRowsPopulateGrowToActualOnlyWhenExceedingInAccountMode(t *testing.T) {
	deny := false
	claim := &v1alpha1.ClaimRef{Namespace: "tenant", Name: "data"}
	pvcs := map[string]*corev1.PersistentVolumeClaim{
		"tenant/data": {Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: strPtr("slow")}},
	}
	classes := map[string]*storagev1.StorageClass{
		"slow": {ObjectMeta: metav1.ObjectMeta{Name: "slow"}, AllowVolumeExpansion: &deny},
	}

	exceeding := func() v1alpha1.LocalVolume {
		lv := statusBaseVolume()
		lv.Spec.Claim = claim
		lv.Spec.RequestedBytes = 1 << 30
		lv.Status.UsedBytes = 50 << 30 // well over the request
		return lv
	}

	t.Run("exceeding in Account mode: populated", func(t *testing.T) {
		lv := exceeding()
		rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, pvcs, true, classes, true)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		if !strings.Contains(rows[0].GrowToActual, "Refused") {
			t.Fatalf("GrowToActual = %q, want it populated and refused (StorageClass slow "+
				"does not allow expansion)", rows[0].GrowToActual)
		}
	})

	t.Run("not exceeding: left empty even though the StorageClass would refuse", func(t *testing.T) {
		lv := statusBaseVolume()
		lv.Spec.Claim = claim // same blocking StorageClass fixture
		rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, pvcs, true, classes, true)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		if rows[0].GrowToActual != "" {
			t.Fatalf("GrowToActual = %q, want empty -- GrowToActual's own reconciler never "+
				"reads the PVC for a volume that is not exceeding", rows[0].GrowToActual)
		}
	})

	t.Run("exceeding but already in Enforce mode: left empty", func(t *testing.T) {
		lv := exceeding()
		lv.Spec.QuotaMode = v1alpha1.QuotaModeEnforce
		rows := buildStatusRows([]v1alpha1.LocalVolume{lv}, pvcs, true, classes, true)
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1", len(rows))
		}
		if rows[0].GrowToActual != "" {
			t.Fatalf("GrowToActual = %q, want empty -- GrowToActual's reconciler refuses to "+
				"act on anything but an Account-mode volume", rows[0].GrowToActual)
		}
	})
}

// TestStatusRowsFilterOnAdoptedProvenance pins the population `status`
// reports on: a natively provisioned LocalVolume is not part of the
// migration and must not appear.
func TestStatusRowsFilterOnAdoptedProvenance(t *testing.T) {
	native := v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-native"},
		Spec: v1alpha1.LocalVolumeSpec{
			Provenance:     v1alpha1.ProvenanceNative,
			RequestedBytes: 1 << 30,
		},
	}
	adopted := v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-adopted"},
		Spec: v1alpha1.LocalVolumeSpec{
			Provenance:     v1alpha1.ProvenanceAdopted,
			RequestedBytes: 1 << 30,
		},
	}

	rows := buildStatusRows([]v1alpha1.LocalVolume{native, adopted}, nil, true, nil, true)
	if len(rows) != 1 || rows[0].Name != "pvc-adopted" {
		t.Fatalf("got rows %+v, want exactly the adopted volume", rows)
	}
}

// TestRenderStatusColumns pins the column set: NAME MODE PHASE USED
// REQUESTED INODES, plus the transition-verdict columns VERDICT,
// SHORTFALL_BYTES, SHORTFALL_INODES, GROWTOACTUAL.
func TestRenderStatusColumns(t *testing.T) {
	rows := []statusRow{
		{Name: "pvc-a", Mode: "Account", Phase: "Ready", UsedBytes: 5 << 30, Requested: 10 << 30, Inodes: 100, Refusal: enforcement.RefusalNone},
	}

	var buf bytes.Buffer
	renderStatus(&buf, rows)
	out := buf.String()

	header := strings.SplitN(out, "\n", 2)[0]
	for _, want := range []string{
		"NAME", "MODE", "PHASE", "USED", "REQUESTED", "INODES",
		"VERDICT", "SHORTFALL_BYTES", "SHORTFALL_INODES", "GROWTOACTUAL",
	} {
		if !strings.Contains(header, want) {
			t.Fatalf("status table header %q is missing column %q", header, want)
		}
	}
	if !strings.Contains(out, "pvc-a") || !strings.Contains(out, "Account") || !strings.Contains(out, "Ready") {
		t.Fatalf("status table body missing expected fields:\n%s", out)
	}
	if !strings.Contains(out, "Allowed") {
		t.Fatalf("status table does not render the RefusalNone verdict as Allowed:\n%s", out)
	}
}

func TestBuildConsumerRowsRanksPerNodeAndPoolWithTheRetainedTotal(t *testing.T) {
	lvn := v1alpha1.LocalVolumeNode{ObjectMeta: metav1.ObjectMeta{Name: "worker-07"},
		Status: v1alpha1.LocalVolumeNodeStatus{NodeID: "w07", Pools: []v1alpha1.PoolStatus{{Name: "default"}, {Name: "fast"}}}}
	vol := func(name, pool string, used int64, phase v1alpha1.VolumePhase) v1alpha1.LocalVolume {
		lv := v1alpha1.LocalVolume{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:   v1alpha1.LocalVolumeSpec{NodeID: "w07", PoolName: pool, Provenance: v1alpha1.ProvenanceNative, Claim: &v1alpha1.ClaimRef{Namespace: "ns", Name: "c-" + name}},
			Status: v1alpha1.LocalVolumeStatus{Phase: phase, UsedBytes: used}}
		if phase == v1alpha1.VolumePhaseRetained {
			now := metav1.Now()
			lv.Status.RetainedAt = &now
			lv.Status.FormerClaim = lv.Spec.Claim
		}
		return lv
	}
	volumes := []v1alpha1.LocalVolume{
		vol("big", "default", 400, v1alpha1.VolumePhaseReady),
		vol("ret", "default", 100, v1alpha1.VolumePhaseRetained),
		vol("fast1", "fast", 50, v1alpha1.VolumePhaseReady),
		{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"}, Spec: v1alpha1.LocalVolumeSpec{NodeID: "w08", PoolName: "default"}, Status: v1alpha1.LocalVolumeStatus{UsedBytes: 9999}},
	}
	pvs := map[string]*corev1.PersistentVolume{"big": {Spec: corev1.PersistentVolumeSpec{PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete}}}

	rows, reports := buildConsumerRows([]v1alpha1.LocalVolumeNode{lvn}, volumes, pvs, true, "", "")
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3 (the w08 volume excluded)", rows)
	}
	if rows[0].Name != "ret" || rows[1].Name != "big" || rows[2].Name != "fast1" {
		t.Errorf("order = %s,%s,%s, want ret,big,fast1 (retained first within default; pools in name order)", rows[0].Name, rows[1].Name, rows[2].Name)
	}
	if rows[0].Reclaim != "unknown" || rows[1].Reclaim != "Delete" {
		t.Errorf("reclaim = %q/%q, want unknown/Delete", rows[0].Reclaim, rows[1].Reclaim)
	}
	if r := reports["worker-07/default"]; r.RetainedBytes != 100 || r.RetainedCount != 1 {
		t.Errorf("default's report = %+v, want 100 bytes / 1 retained", r)
	}

	// --pool narrows; PVs Forbidden degrades RECLAIM to Unknown.
	rows, _ = buildConsumerRows([]v1alpha1.LocalVolumeNode{lvn}, volumes, nil, false, "worker-07", "fast")
	if len(rows) != 1 || rows[0].Name != "fast1" || rows[0].Reclaim != "Unknown (PersistentVolumes not readable)" {
		t.Errorf("narrowed rows = %+v", rows)
	}
}

// TestRenderConsumersPrintsTheTotalPerPool checks the header by column
// name, not by a literal tab-joined string: renderConsumers prints
// through text/tabwriter (matching renderAdoptable and renderStatus in
// this same file), which replaces every "\t" cell separator with
// space-padding on Flush -- no literal tab survives into the rendered
// output. TestRenderStatusColumns and TestAdoptableReportStatesNoByteUsage
// check their own headers the same column-by-column way for exactly this
// reason.
func TestRenderConsumersPrintsTheTotalPerPool(t *testing.T) {
	var out bytes.Buffer
	renderConsumers(&out, []consumerRow{{Node: "w", Pool: "p", Name: "v", Phase: "Retained", Claim: "ns/c", UsedBytes: 5, Reclaim: "Retain", Provenance: "Native"}},
		map[string]exhaustion.Report{"w/p": {RetainedBytes: 5, RetainedCount: 1}})
	got := out.String()
	header := strings.SplitN(got, "\n", 2)[0]
	for _, want := range []string{"NODE", "POOL", "NAME", "PHASE", "CLAIM", "USED", "RECLAIM", "PROVENANCE"} {
		if !strings.Contains(header, want) {
			t.Errorf("render header %q lacks column %q", header, want)
		}
	}
	if !strings.Contains(got, "w/p: 5 held by 1 retained volume") {
		t.Errorf("render lacks the per-pool total line:\n%s", got)
	}
}
