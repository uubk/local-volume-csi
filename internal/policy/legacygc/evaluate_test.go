// SPDX-License-Identifier: Apache-2.0

package legacygc

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/legacygc/legacygctest"
)

// Fixture constants, aliasing legacygctest's so the table below -- which predates
// the split into internal/policy/legacygc/legacygctest -- did not need to be
// rewritten identifier by identifier. otherTestNode has no controller-side
// consumer and stays local.
const (
	testNode     = legacygctest.TestNode
	testPoolName = legacygctest.TestPoolName
	testPoolPath = legacygctest.TestPoolPath

	legacyPVName = legacygctest.LegacyPVName
	legacyPath   = legacygctest.LegacyPath

	// otherTestNode is a SECOND node, fully served rather than merely absent, so
	// "different node is not a collision" cannot pass just because the other PV failed
	// to resolve a node at all.
	otherTestNode = "node-b"
)

// The policy and controller tests share these fixture builders.
var (
	legacyPV             = legacygctest.LegacyPV
	poolWithGC           = legacygctest.PoolWithGC
	oneNode              = legacygctest.OneNode
	readyStatus          = legacygctest.ReadyStatus
	adoptedVolume        = legacygctest.AdoptedVolume
	releasedDeletePolicy = legacygctest.ReleasedDeletePolicy
	releasedRetainPolicy = legacygctest.ReleasedRetainPolicy
	boundDeletePolicy    = legacygctest.BoundDeletePolicy
	provisionedBy        = legacygctest.ProvisionedBy
	atPath               = legacygctest.AtPath
	named                = legacygctest.Named
)

// withoutAnnotation drops the provisioned-by annotation. Applied AFTER a
// policy option in a row's option list, so it overrides what that option
// set. Used only by this package's own table, so it stays here rather than
// travelling to legacygctest.
func withoutAnnotation(pv *corev1.PersistentVolume) {
	delete(pv.Annotations, AnnotationProvisionedBy)
}

// collecting stamps AnnotationCollectingAt, the marker the
// reconciler writes once the cleanup record exists. Presence is what
// matters, not the value (Collecting's own contract), so the timestamp
// here is only shaped like a real one.
func collecting(pv *corev1.PersistentVolume) {
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationCollectingAt] = "2026-09-11T00:00:00Z"
}

// deleting sets a DeletionTimestamp -- a PV already on its way out, whose
// pv-protection finalizer can hold it in Terminating for a long time.
func deleting(pv *corev1.PersistentVolume) {
	now := metav1.NewTime(metav1.Now().Time)
	pv.DeletionTimestamp = &now
}

// onNode overrides the PV's node affinity to name a different node --
// for the collision rows, where an otherPVs fixture must resolve
// to a node other than testNode.
func onNode(nodeName string) func(*corev1.PersistentVolume) {
	return func(pv *corev1.PersistentVolume) {
		pv.Spec.NodeAffinity = legacygctest.HostnameAffinity(nodeName)
	}
}

// withoutNodeAffinity clears the PV's node affinity entirely — the other unresolvable
// shape besides naming a nonexistent node, which resolveNode refuses for a different
// reason, and the fail-closed handling must hold for both.
func withoutNodeAffinity(pv *corev1.PersistentVolume) {
	pv.Spec.NodeAffinity = nil
}

// twoNodes is oneNode() plus otherTestNode, both carrying only the
// default identity label -- for the "different node" row.
func twoNodes() []corev1.Node {
	return append(oneNode(), corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   otherTestNode,
			Labels: map[string]string{"kubernetes.io/hostname": otherTestNode},
		},
	})
}

// readyStatusOnTwoNodes is readyStatus() plus otherTestNode, served exactly as
// testNode, so "not a collision" in the row that uses it is because the NODE
// differs, not because the second node failed to resolve.
func readyStatusOnTwoNodes() map[string]*v1alpha1.LocalVolumeNode {
	status := readyStatus()
	status[otherTestNode] = &v1alpha1.LocalVolumeNode{
		ObjectMeta: metav1.ObjectMeta{Name: otherTestNode},
		Status: v1alpha1.LocalVolumeNodeStatus{
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Healthy", Message: "node is healthy"},
			},
			Pools: []v1alpha1.PoolStatus{
				{Name: testPoolName, Path: testPoolPath},
			},
		},
	}
	return status
}

// otherAdoptedVolume is adoptedVolume() renamed, for the LocalVolume collision row.
// Naming it anything other than legacyPVName is what makes it reachable without also
// tripping RefusalAdopted, which is keyed on the same name and returns first.
func otherAdoptedVolume() *v1alpha1.LocalVolume {
	lv := adoptedVolume()
	lv.Name = "other"
	return lv
}

// otherAdoptedVolumeAtPath is otherAdoptedVolume() with its path
// overridden -- for the nested-path collision row, which needs a
// path DIFFERENT from legacyPath (a subdirectory of it) but the same
// node.
func otherAdoptedVolumeAtPath(path string) *v1alpha1.LocalVolume {
	lv := otherAdoptedVolume()
	lv.Spec.Path = path
	return lv
}

// otherAdoptedVolumeWith is otherAdoptedVolume() with its path AND
// spec.nodeID overridden -- for the identity-recognition rows,
// which need a NodeID value independent of testNode (a value no current
// node presents, or an empty one) while still colliding on path.
func otherAdoptedVolumeWith(path, nodeID string) *v1alpha1.LocalVolume {
	lv := otherAdoptedVolume()
	lv.Spec.Path = path
	lv.Spec.NodeID = nodeID
	return lv
}

// otherAdoptedVolumeInPool is otherAdoptedVolumeWith plus a PoolName
// override -- for the cross-key row, where the OTHER LocalVolume
// belongs to a DIFFERENT pool (and therefore a different
// nodeIdentityKey) than pv's own containing pool.
func otherAdoptedVolumeInPool(path, poolName, nodeID string) *v1alpha1.LocalVolume {
	lv := otherAdoptedVolumeWith(path, nodeID)
	lv.Spec.PoolName = poolName
	return lv
}

// otherPoolNodeIdentityKey is a SECOND nodeIdentityKey, distinct from the
// default -- for the cross-key row, which needs two pools whose
// keys disagree about the same physical node's identity.
const otherPoolNodeIdentityKey = "custom.io/identity"

// otherKeyPool is a SECOND pool, keyed differently, at a path deliberately unrelated to
// legacyPath: the collision check resolves a LocalVolume's pool by name alone, never by
// path containment.
func otherKeyPool() v1alpha1.LocalVolumePool {
	return v1alpha1.LocalVolumePool{
		ObjectMeta: metav1.ObjectMeta{Name: "pool-b"},
		Spec: v1alpha1.LocalVolumePoolSpec{
			Path:            "/var/lib/other-pool",
			NodeIdentityKey: otherPoolNodeIdentityKey,
		},
	}
}

// nodesWithStaleIdentity is oneNode() plus a leftover label under the other pool's key
// — the shape left behind when a node moves between pools with different keys, since
// nothing clears the old key's label.
func nodesWithStaleIdentity(staleValue string) []corev1.Node {
	nodes := oneNode()
	nodes[0].Labels[otherPoolNodeIdentityKey] = staleValue
	return nodes
}

// finalizerNodeCleanupValue mirrors the controller half's finalizerNodeCleanup
// literal (internal/controller/legacygc/reconciler.go). Evaluate never reads an
// existing record's finalizers -- cleanupRecord below sets one only for realism --
// so the pure half restates the string rather than importing the controller half,
// the same choice reconciler.go itself makes for agent.FinalizerNodeCleanup.
const finalizerNodeCleanupValue = "localvolume.k8s.maxf.dev/node-cleanup"

// cleanupRecord is a LocalVolume that IS one of GC's own in-flight
// records -- spec.legacyCleanup is set EXPLICITLY true.
func cleanupRecord() *v1alpha1.LocalVolume {
	return &v1alpha1.LocalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:       legacyPVName,
			Finalizers: []string{finalizerNodeCleanupValue},
		},
		Spec: v1alpha1.LocalVolumeSpec{
			NodeID:            testNode,
			PoolName:          testPoolName,
			Path:              legacyPath,
			RequestedBytes:    1 << 30,
			OvercommitPercent: 100,
			Provenance:        v1alpha1.ProvenanceNative,
			QuotaMode:         v1alpha1.QuotaModeAccount,
			LegacyCleanup:     true,
		},
	}
}

// releasedRecord is cleanupRecord() after the node agent's release():
// deletion requested, releasedAt set.
func releasedRecord() *v1alpha1.LocalVolume {
	rec := cleanupRecord()
	now := metav1.Now()
	rec.DeletionTimestamp = &now
	rec.Status.ReleasedAt = &now
	return rec
}

// TestEvaluate is the whole decision surface. Each row names the
// implementation it would catch, because a row that cannot fail is worse
// than no row: this project has found "an assertion that cannot fail"
// four times, twice inside countermeasures built to prevent it.
func TestEvaluate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pv       *corev1.PersistentVolume
		existing *v1alpha1.LocalVolume
		pools    []v1alpha1.LocalVolumePool
		want     Disposition
		refusal  Refusal
		catches  string

		// otherPVs and otherVolumes are the collision inputs.
		// Both default to nil (no collision candidates), which every
		// pre-existing row above relies on implicitly.
		otherPVs     []corev1.PersistentVolume
		otherVolumes []v1alpha1.LocalVolume
		// nodes and nodeStatus override oneNode()/readyStatus() for
		// rows that need a SECOND, fully-served node (only the
		// "different node" collision row does). nil means "use the
		// single-node default", so every pre-existing row is unaffected.
		nodes      []corev1.Node
		nodeStatus map[string]*v1alpha1.LocalVolumeNode

		// checkFields gates the assertions below, because an unchecked field defaults to
		// the zero value and this table must never let "" pass as an expectation when it
		// means "not asserted here". Set on the rows whose values are copied straight into
		// a real object.
		checkFields  bool
		wantPath     string
		wantNodeID   string
		wantNodeName string
		// wantPool is whether Verdict.Pool must be non-nil -- the pool
		// VALUE isn't compared (poolWithGC constructs a fresh struct
		// each call), only that resolution reached far enough to
		// populate it.
		wantPool bool
	}{
		{
			name:         "a released legacy PV inside a Delete-policy pool is cleaned",
			pv:           legacyPV(releasedDeletePolicy),
			pools:        []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:         DispositionClean,
			catches:      "any gate below firing on the happy path",
			checkFields:  true,
			wantPath:     legacyPath,
			wantNodeID:   testNode,
			wantNodeName: testNode,
			wantPool:     true,
		},
		{
			name:    "a PV with no provisioned-by annotation is ignored, not refused",
			pv:      legacyPV(releasedDeletePolicy, withoutAnnotation),
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:    DispositionIgnore,
			catches: "a two-way disposition that Warning-events every PV in the cluster",
		},
		{
			name:  "a PV provisioned by a DIFFERENT external provisioner is ignored",
			pv:    legacyPV(releasedDeletePolicy, provisionedBy("ebs.csi.aws.com")),
			pools: []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:  DispositionIgnore,
			catches: "a check for annotation PRESENCE rather than its VALUE, which would " +
				"make this driver delete another CSI driver's stranded volumes",
		},
		{
			name:  "a Bound PV is ignored",
			pv:    legacyPV(boundDeletePolicy),
			pools: []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:  DispositionIgnore,
			catches: "a phase check that admits anything but Released -- the one that " +
				"would delete a volume a workload is currently writing to",
		},
		{
			name:  "a Released PV under Retain reclaim policy is ignored",
			pv:    legacyPV(releasedRetainPolicy),
			pools: []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:  DispositionIgnore,
			catches: "dropping the reclaimPolicy check, which would delete exactly the " +
				"volumes the migration runbook tells operators to patch Retain to PROTECT",
		},
		{
			name:  "a PV already being deleted is ignored",
			pv:    legacyPV(releasedDeletePolicy, deleting),
			pools: []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:  DispositionIgnore,
			catches: "acting on an object on its way out, whose pv-protection finalizer " +
				"can hold it in Terminating for a long time",
		},
		{
			name:     "a PV with an ADOPTED LocalVolume is refused, never cleaned",
			pv:       legacyPV(releasedDeletePolicy),
			existing: adoptedVolume(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse,
			refusal:  RefusalAdopted,
			catches: "THE interlock. Without it GC deletes the directory an adopted " +
				"LocalVolume is accounting for: silent data loss on migrated production data",
		},
		{
			name:     "a PV with GC's OWN cleanup record is cleaned, not refused",
			pv:       legacyPV(releasedDeletePolicy),
			existing: cleanupRecord(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionClean,
			catches: "an interlock that keys on the LocalVolume EXISTING rather than on " +
				"spec.legacyCleanup, which would deadlock GC against its own record " +
				"after the first pass",
			// The short-circuit reads Path and NodeID from the EXISTING record and does not
			// run resolution at all, so NodeName and Pool are asserted at their zero value —
			// that is itself the pin, since a wrongly helpful implementation would resolve
			// them anyway.
			checkFields:  true,
			wantPath:     legacyPath,
			wantNodeID:   testNode,
			wantNodeName: "",
			wantPool:     false,
		},
		{
			name:     "a marked record SURVIVES a policy flip to Retain",
			pv:       legacyPV(releasedDeletePolicy),
			existing: cleanupRecord(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCRetain)},
			want:     DispositionClean,
			catches: "an Evaluate that re-resolves and re-gates its OWN in-flight record. " +
				"It must not: an operator setting the policy back to " +
				"Retain mid-collection would strand a half-removed directory forever. " +
				"THIS IS THE ONLY ROW THAT CAN SEE IT -- the happy-path marked-record row " +
				"above pairs the record with a Delete pool, where the correct short-circuit " +
				"and a full re-walk both return Clean. That is a coinciding fixture",
			// Same short-circuit as the row above, same source (the
			// EXISTING record) for the same reason -- the pool's policy
			// is irrelevant to this branch, which is the entire point of
			// the row.
			checkFields:  true,
			wantPath:     legacyPath,
			wantNodeID:   testNode,
			wantNodeName: "",
			wantPool:     false,
		},
		{
			name:     "a released cleanup record finishes",
			pv:       legacyPV(releasedDeletePolicy),
			existing: releasedRecord(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionFinish,
			catches: "GC never finishing on the signal -- the record parks at Releasing/Released " +
				"with its finalizer forever",
		},
		{
			name:     "a released cleanup record on a PV flipped to Retain STILL finishes (the record, not the PV)",
			pv:       legacyPV(releasedRetainPolicy),
			existing: releasedRecord(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionFinish,
			catches: "the Released check placed AFTER the Ours gate: a Retain-flipped PV returns Ignore " +
				"and the finished record holds its finalizer forever",
		},
		{
			name:     "an annotated PV with NO record is RecordVanished, not Finish",
			pv:       legacyPV(releasedDeletePolicy, collecting),
			existing: nil,
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse, refusal: RefusalRecordVanished,
			catches: "an admin's hand-cleared finalizer read as 'directory " +
				"gone', deleting the only object naming a directory still on disk",
		},
		{
			name:     "an UNreleased cleanup record still resumes as Clean",
			pv:       legacyPV(releasedDeletePolicy, collecting),
			existing: cleanupRecord(),
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionClean,
			catches:  "reading a marked-but-unreleased record as finished",
		},
		{
			name:    "a path outside every pool is refused",
			pv:      legacyPV(releasedDeletePolicy, atPath("/opt/local-path-provisioner/pvc-x")),
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:    DispositionRefuse,
			refusal: Refusal(adoption.RefusalPathOutsideEveryPool),
			catches: "the containment gate. This is the MEASURED common case -- a " +
				"stock upstream install on ext4 -- not an exotic one",
			// NodeID stays "" because adoption populates it only when the PV is fully
			// adoptable, which this row never reaches. NodeName is still testNode, because
			// adoption sets it whenever node resolution succeeded even on a later refusal —
			// so swapping this branch's NodeName for NodeID would silently blank it here.
			checkFields:  true,
			wantPath:     "/opt/local-path-provisioner/pvc-x",
			wantNodeID:   "",
			wantNodeName: testNode,
			wantPool:     false,
		},
		{
			name:    "a pool at the default Retain policy is refused",
			pv:      legacyPV(releasedDeletePolicy),
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCRetain)},
			want:    DispositionRefuse,
			refusal: RefusalPolicyRetain,
			catches: "the opt-in gate. Removing it makes a fresh install begin " +
				"deleting data the moment it is deployed",
			// Containment and node identity DID succeed here (only the
			// policy gate refused), so unlike PathOutsideEveryPool above,
			// every field is populated -- Verdict doc comment: "Set only
			// on DispositionClean and on RefusalPolicyRetain".
			checkFields:  true,
			wantPath:     legacyPath,
			wantNodeID:   testNode,
			wantNodeName: testNode,
			wantPool:     true,
		},
		{
			name: "a second PersistentVolume naming the same path on the same node is refused",
			// pv is stranded: upstream's FailedDeleteThreshold abandoned it in Released
			// forever with its directory intact, and pv-2 was then provisioned at the SAME
			// path, which upstream's configurable pathPattern makes reachable.
			pv:       legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{*legacyPV(named("pv-2"), boundDeletePolicy)},
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse,
			refusal:  RefusalPathCollision,
			catches: "an interlock keyed on the PV NAME while the blast radius is keyed on " +
				"the PATH: RefusalAdopted above refuses on the PV's own name, but what a " +
				"collection destroys is verdict.Path",
		},
		{
			name: "the same path on a DIFFERENT node is not a collision",
			// Pools are per-node and project IDs are allocated per node, so the same absolute
			// path on two nodes names two unrelated directories. Refusing here would make GC
			// useless on any cluster with a uniform pool layout.
			pv: legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{
				*legacyPV(named("pv-2"), boundDeletePolicy, onNode(otherTestNode)),
			},
			pools:      []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			nodes:      twoNodes(),
			nodeStatus: readyStatusOnTwoNodes(),
			want:       DispositionClean,
			catches:    "a collision check that compares the path alone and ignores the node",
		},
		{
			name: "a LocalVolume naming the same path on the same node is refused",
			// The other half of the blast radius: an adopted volume's
			// record names spec.path directly, so this needs no PV to
			// be reachable.
			pv:           legacyPV(releasedDeletePolicy),
			otherVolumes: []v1alpha1.LocalVolume{*otherAdoptedVolume()},
			pools:        []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:         DispositionRefuse,
			refusal:      RefusalPathCollision,
			catches:      "a collision check that looks only at PersistentVolumes",
		},
		{
			name: "a trailing separator does not hide a collision",
			// os.RemoveAll normalises; a bare == does not. legacyPath+"/" names the SAME
			// directory, and hand-written legacy PVs are where that spelling is reachable.
			pv:       legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{*legacyPV(named("pv-2"), boundDeletePolicy, atPath(legacyPath+"/"))},
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse,
			refusal:  RefusalPathCollision,
			catches:  "a collision check comparing raw, un-cleaned strings",
		},
		{
			name: "a doubled separator does not hide a collision",
			// testPoolPath+"//"+... cleans to exactly legacyPath.
			pv: legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{*legacyPV(
				named("pv-2"), boundDeletePolicy,
				atPath(testPoolPath+"//"+legacyPVName+"_default_legacy-pvc"),
			)},
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:    DispositionRefuse,
			refusal: RefusalPathCollision,
			catches: "a collision check comparing raw, un-cleaned strings",
		},
		{
			name: "a LocalVolume nested INSIDE the path being collected is a collision",
			// Reachable with no exotic configuration: two upstream classes with nested
			// pathPatterns put a stranded PV at the PARENT of a live volume's directory, and
			// collecting the parent recursively destroys the nested child.
			pv:           legacyPV(releasedDeletePolicy),
			otherVolumes: []v1alpha1.LocalVolume{*otherAdoptedVolumeAtPath(legacyPath + "/data")},
			pools:        []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:         DispositionRefuse,
			refusal:      RefusalPathCollision,
			catches:      "a collision check that compares paths for EQUALITY only, missing containment",
		},
		{
			name: "a PersistentVolume nested INSIDE the path being collected is a collision",
			// Same hazard as the row above, PV half.
			pv:       legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{*legacyPV(named("pv-2"), boundDeletePolicy, atPath(legacyPath+"/data"))},
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse,
			refusal:  RefusalPathCollision,
			catches:  "a collision check that compares paths for EQUALITY only, missing containment",
		},
		{
			name: "the path being collected nested INSIDE another PV's directory is ALSO a collision",
			// The reverse direction: collecting the nested PV would remove a slice of the
			// parent's own exclusive project tree even though its root survives. The quota
			// model treats everything under a volume's root as that volume's data, so this is
			// the same hazard rather than a different one.
			pv:       legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{*legacyPV(named("pv-parent"), boundDeletePolicy, atPath(testPoolPath))},
			pools:    []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:     DispositionRefuse,
			refusal:  RefusalPathCollision,
			catches:  "a containment check applied in only ONE direction",
		},
		{
			name: "a same-path PV whose OWN node cannot be resolved fails CLOSED",
			// pv-2 shares pv's exact path but names a node that does not exist, so no node
			// resolves for it. A guard whose failure mode is os.RemoveAll must not read
			// "cannot tell" as "safe".
			pv: legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{
				*legacyPV(named("pv-2"), boundDeletePolicy, onNode("node-that-does-not-exist")),
			},
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:    DispositionRefuse,
			refusal: RefusalPathCollision,
			catches: "a guard that fails OPEN (treats an unresolved other-PV node as \"different\", " +
				"hence \"safe\") instead of failing closed",
		},
		{
			name: "a same-path PV with NO nodeAffinity at all also fails CLOSED",
			// The OTHER unresolvable shape: no affinity declared at all rather than one naming
			// a node that is gone. Only the "nonexistent node" half was pinned by the row above.
			pv: legacyPV(releasedDeletePolicy),
			otherPVs: []corev1.PersistentVolume{
				*legacyPV(named("pv-2"), boundDeletePolicy, withoutNodeAffinity),
			},
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:    DispositionRefuse,
			refusal: RefusalPathCollision,
			catches: "a guard that fails OPEN when the other PV declares no nodeAffinity at all",
		},
		{
			name: "an identical-path LocalVolume with an UNRECOGNISED NodeID fails CLOSED",
			// spec.nodeID and a pool's nodeIdentityKey are immutable, but the VALUE of that
			// key's label on the Node is not. This models a LocalVolume recorded before the
			// node was relabelled, so nothing currently presents that value and the collision
			// cannot be ruled out.
			pv:           legacyPV(releasedDeletePolicy),
			otherVolumes: []v1alpha1.LocalVolume{*otherAdoptedVolumeWith(legacyPath, "stale-relabelled-node-id")},
			pools:        []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:         DispositionRefuse,
			refusal:      RefusalPathCollision,
			catches: "a LocalVolume comparison that trusts a stored NodeID even after the node's " +
				"label value has moved on since the record was created",
		},
		{
			name: "a nested LocalVolume with an EMPTY NodeID fails CLOSED",
			// Guards a distinct bug from the row above: an empty
			// spec.nodeID must NOT read as "recognised" merely because a
			// Node's label map returns "" (Go's zero value) for a key it
			// never set.
			pv:           legacyPV(releasedDeletePolicy),
			otherVolumes: []v1alpha1.LocalVolume{*otherAdoptedVolumeWith(legacyPath+"/data", "")},
			pools:        []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)},
			want:         DispositionRefuse,
			refusal:      RefusalPathCollision,
			catches: "an empty NodeID matching a Node's missing label via a Go map's zero value, " +
				"read as \"recognised\" instead of failing closed",
		},
		{
			name: "a LocalVolume recorded under a DIFFERENT pool's key is still a collision",
			// testNode used to belong to pool-b and still carries its stale label, so
			// "other" was recorded with a spec.nodeID under pool-b's key rather than the
			// default key pv resolves under.
			pv: legacyPV(releasedDeletePolicy),
			otherVolumes: []v1alpha1.LocalVolume{
				*otherAdoptedVolumeInPool(legacyPath, "pool-b", "stale-identity-value"),
			},
			pools:   []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete), otherKeyPool()},
			nodes:   nodesWithStaleIdentity("stale-identity-value"),
			want:    DispositionRefuse,
			refusal: RefusalPathCollision,
			catches: "a comparison that reads lv.Spec.NodeID and this PV's nodeID as though they " +
				"were drawn from the SAME nodeIdentityKey, when nothing guarantees that",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := tc.nodes
			if nodes == nil {
				nodes = oneNode()
			}
			nodeStatus := tc.nodeStatus
			if nodeStatus == nil {
				nodeStatus = readyStatus()
			}
			got := Evaluate(tc.pv, tc.existing, nodes, tc.pools, nodeStatus, tc.otherPVs, tc.otherVolumes)
			if got.Disposition != tc.want {
				t.Errorf("disposition = %q, want %q (catches: %s)\nmessage: %s",
					got.Disposition, tc.want, tc.catches, got.Message)
			}
			if tc.refusal != "" && got.Refusal != tc.refusal {
				t.Errorf("refusal = %q, want %q (catches: %s)", got.Refusal, tc.refusal, tc.catches)
			}
			if tc.checkFields {
				if got.Path != tc.wantPath {
					t.Errorf("Path = %q, want %q (catches: %s)", got.Path, tc.wantPath, tc.catches)
				}
				if got.NodeID != tc.wantNodeID {
					t.Errorf("NodeID = %q, want %q (catches: %s)", got.NodeID, tc.wantNodeID, tc.catches)
				}
				if got.NodeName != tc.wantNodeName {
					t.Errorf("NodeName = %q, want %q (catches: %s)",
						got.NodeName, tc.wantNodeName, tc.catches)
				}
				if (got.Pool != nil) != tc.wantPool {
					t.Errorf("Pool set = %v, want %v (catches: %s)",
						got.Pool != nil, tc.wantPool, tc.catches)
				}
			}
		})
	}
}

// Pins that PathOutsideEveryPool is the EXPECTED refusal here rather than an exceptional
// one: an operator who has never opted into anything needs to learn it is the ordinary
// outcome for a stock upstream install, not a driver bug to chase.
func TestPathOutsideEveryPoolMessageIsExpectedNotExceptional(t *testing.T) {
	pv := legacyPV(releasedDeletePolicy, atPath("/opt/local-path-provisioner/pvc-x"))
	pools := []v1alpha1.LocalVolumePool{poolWithGC(v1alpha1.LegacyGCDelete)}

	got := Evaluate(pv, nil, oneNode(), pools, readyStatus(), nil, nil)
	if got.Disposition != DispositionRefuse || got.Refusal != Refusal(adoption.RefusalPathOutsideEveryPool) {
		t.Fatalf("want DispositionRefuse/PathOutsideEveryPool, got %q/%q: %s",
			got.Disposition, got.Refusal, got.Message)
	}
	// The wrapper's own tokens pin that legacygc's text is present; testPoolName and
	// testPoolPath pin that adoption's original text -- which names every pool
	// considered -- survives verbatim INSIDE it rather than being replaced.
	for _, want := range []string{"EXPECTED", "not a fault", testPoolName, testPoolPath} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q does not contain %q -- this refusal's message must say it "+
				"is the expected outcome, and adoption's own pool-naming detail must "+
				"survive inside it", got.Message, want)
		}
	}
}
