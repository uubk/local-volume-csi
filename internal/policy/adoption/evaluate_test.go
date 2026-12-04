// SPDX-License-Identifier: Apache-2.0

package adoption_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
	"github.com/uubk/local-volume-csi/internal/policy/adoption/adoptiontest"
)

// localSourcePV carries spec.local instead -- legacy GC names both and
// upstream emits either depending on configuration.
func localSourcePV() *corev1.PersistentVolume {
	pv := adoptiontest.BasePV("pvc-local-source")
	pv.Spec.Local = &corev1.LocalVolumeSource{Path: adoptiontest.LegacyPath}
	return pv
}

// pvOnNode is adoptiontest.LegacyPV with its affinity retargeted to nodeName.
func pvOnNode(nodeName string) *corev1.PersistentVolume {
	pv := adoptiontest.LegacyPV()
	pv.Spec.NodeAffinity = adoptiontest.HostnameAffinity(nodeName)
	return pv
}

// pvMatchingEveryNode's affinity requires a label every node in
// twoNodes() carries, evaluated with Exists rather than a specific
// hostname -- the shape a hand-written legacy PV, not upstream's own
// output, might carry.
func pvMatchingEveryNode() *corev1.PersistentVolume {
	pv := adoptiontest.LegacyPV()
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: "topology.example.com/zone", Operator: corev1.NodeSelectorOpExists},
					},
				},
			},
		},
	}
	return pv
}

func pvWithoutAffinity() *corev1.PersistentVolume {
	pv := adoptiontest.LegacyPV()
	pv.Spec.NodeAffinity = nil
	return pv
}

// pvWithNilRequired carries spec.nodeAffinity: {} -- present, but with no
// required term. This is the shape a hand-written or hand-edited legacy
// PV manifest can carry (the apiserver has no CEL rule forcing Required
// to be set whenever NodeAffinity is), and it is what pvWithoutAffinity
// above does NOT exercise: that fixture leaves NodeAffinity itself nil,
// which only reaches the OTHER half of resolveNode's guard.
func pvWithNilRequired() *corev1.PersistentVolume {
	pv := adoptiontest.LegacyPV()
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: nil}
	return pv
}

// pvWithInvalidSelector carries a nodeAffinity NewNodeSelector itself
// rejects: an In operator with an empty Values slice, which
// labels.NewRequirement refuses with "for 'in', 'notin' operators, values
// set can't be empty" (measured against k8s.io/component-helpers
// v0.36.2). This is the only fixture that reaches resolveNode's
// NewNodeSelector error branch rather than its two nil-guard branches.
func pvWithInvalidSelector() *corev1.PersistentVolume {
	pv := adoptiontest.LegacyPV()
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{
		Required: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{
						{Key: "kubernetes.io/hostname", Operator: corev1.NodeSelectorOpIn, Values: []string{}},
					},
				},
			},
		},
	}
	return pv
}

// nodeWithoutIdentityLabel is adoptiontest.OneNode() again, spelled out
// under its own name: the row it serves is discriminated by the POOL (a
// custom identity key), not by anything different about the node --
// adoptiontest.OneNode() never carries anything but the default hostname
// label.
func nodeWithoutIdentityLabel() []corev1.Node {
	return adoptiontest.OneNode()
}

func twoNodes() []corev1.Node {
	return []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "worker-07",
				Labels: map[string]string{
					"kubernetes.io/hostname":    "worker-07",
					"topology.example.com/zone": "a",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "worker-08",
				Labels: map[string]string{
					"kubernetes.io/hostname":    "worker-08",
					"topology.example.com/zone": "a",
				},
			},
		},
	}
}

func onePool() []v1alpha1.LocalVolumePool {
	return []v1alpha1.LocalVolumePool{adoptiontest.BasePool()}
}

// poolSelectingNobody's nodeSelector requires a label none of the node
// fixtures carry.
func poolSelectingNobody() []v1alpha1.LocalVolumePool {
	pool := adoptiontest.BasePool()
	pool.Spec.NodeSelector = map[string]string{"disk": "ssd"}
	return []v1alpha1.LocalVolumePool{pool}
}

// customKeyPool is onePool() with a non-default nodeIdentityKey -- the
// discriminating fixture against a wrong implementation that resolves
// identity from the node's name. Under the default key the node's name
// and its identity coincide, so only a custom key can tell the two
// implementations apart.
func customKeyPool() []v1alpha1.LocalVolumePool {
	pool := adoptiontest.BasePool()
	pool.Spec.NodeIdentityKey = "topology.example.com/rack"
	return []v1alpha1.LocalVolumePool{pool}
}

// notXFSStatus is adoptiontest.ReadyStatus() with the Ready condition
// flipped False -- the measured shape of the proxy for "this filesystem
// cannot back a quota".
func notXFSStatus() map[string]*v1alpha1.LocalVolumeNode {
	status := adoptiontest.ReadyStatus()
	status[adoptiontest.TestNode].Status.Conditions[0] = metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse,
		Reason: "NotXFS", Message: "pool filesystem is ext4, not XFS",
	}
	return status
}

// readyButPoolMissing is adoptiontest.ReadyStatus() with the pool absent
// from status.pools -- the presence-vs-health distinction.
func readyButPoolMissing() map[string]*v1alpha1.LocalVolumeNode {
	status := adoptiontest.ReadyStatus()
	status[adoptiontest.TestNode].Status.Pools = nil
	return status
}

func TestEvaluate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pv      *corev1.PersistentVolume
		nodes   []corev1.Node
		pools   []v1alpha1.LocalVolumePool
		status  map[string]*v1alpha1.LocalVolumeNode
		want    adoption.Refusal // "" means adoptable
		catches string
	}{
		{
			name: "a hostPath PV inside a serving pool is adoptable",
			pv:   adoptiontest.LegacyPV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want:    "",
			catches: "an implementation that refuses everything",
		},
		{
			name: "a local-source PV is adoptable too",
			pv:   localSourcePV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: "",
			catches: "reading only spec.hostPath. Both HostPath and Local count, and " +
				"upstream emits either depending on configuration",
		},
		{
			name: "a PV with neither source is refused",
			pv:   adoptiontest.NFSPV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want:    adoption.RefusalNotALocalVolume,
			catches: "a nil dereference on spec.hostPath",
		},
		{
			name: "a PV whose affinity matches no node is refused",
			pv:   pvOnNode("ghost"), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalNodeAffinityUnresolved,
			catches: "resolving the node name from the affinity STRUCTURE without " +
				"checking such a node exists",
		},
		{
			name: "a PV whose affinity matches two nodes is refused",
			pv:   pvMatchingEveryNode(), nodes: twoNodes(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalNodeAffinityUnresolved,
			catches: "taking the FIRST match. A local volume exists on exactly one " +
				"disk; adopting it onto a guess is silent data loss at the swap",
		},
		{
			name: "a PV with no nodeAffinity at all is refused",
			pv:   pvWithoutAffinity(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want:    adoption.RefusalNodeAffinityUnresolved,
			catches: "a nil dereference on spec.nodeAffinity.Required",
		},
		{
			name: "a PV whose nodeAffinity carries no required term is refused",
			pv:   pvWithNilRequired(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalNodeAffinityUnresolved,
			catches: "trimming the Required == nil check as redundant with the " +
				"NodeAffinity == nil check above it -- nodeaffinity.NewNodeSelector(nil) " +
				"panics with a nil pointer dereference (measured), so this guard is " +
				"load-bearing rather than defensive noise",
		},
		{
			name: "a PV with a selector NewNodeSelector rejects is refused",
			pv:   pvWithInvalidSelector(), nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalNodeAffinityUnresolved,
			catches: "not checking NewNodeSelector's error at all -- an In operator with " +
				"an empty Values slice is a parse error, not a selector that matches nothing",
		},
		{
			name: "a node hosting no pool is refused",
			pv:   adoptiontest.LegacyPV(), nodes: adoptiontest.OneNode(), pools: poolSelectingNobody(), status: adoptiontest.ReadyStatus(),
			want:    adoption.RefusalNoPoolsOnNode,
			catches: "ignoring the pool's nodeSelector",
		},
		{
			name:  "a path outside every pool is refused",
			pv:    adoptiontest.PVAtPath("/opt/local-path-provisioner/pvc-x_default_y"),
			nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalPathOutsideEveryPool,
			catches: "no containment check. MEASURED: this is upstream's DEFAULT " +
				"path and it is on the root filesystem, so it is the common case " +
				"rather than an exotic one",
		},
		{
			name:  "a sibling path that merely shares a prefix is refused",
			pv:    adoptiontest.PVAtPath("/var/lib/local-volume-evil/pvc-x"),
			nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want:    adoption.RefusalPathOutsideEveryPool,
			catches: "a bare strings.HasPrefix containment check",
		},
		{
			name:  "the pool root itself is refused",
			pv:    adoptiontest.PVAtPath("/var/lib/local-volume"),
			nodes: adoptiontest.OneNode(), pools: onePool(), status: adoptiontest.ReadyStatus(),
			want: adoption.RefusalPathOutsideEveryPool,
			catches: "containment that accepts the root. Adopting the pool root " +
				"means a delete would rm -rf every other volume in it",
		},
		{
			name: "a node with no LocalVolumeNode published is refused",
			pv:   adoptiontest.LegacyPV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: nil,
			want:    adoption.RefusalPoolNotServing,
			catches: "treating a missing status as healthy",
		},
		{
			name: "a node whose Ready condition is False is refused",
			pv:   adoptiontest.LegacyPV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: notXFSStatus(),
			want: adoption.RefusalPoolNotServing,
			catches: "not reading the node's verdict at all. This is the ONLY " +
				"controller-side proxy for \"this filesystem can hold a quota\" " +
				"; without it, an ext4 pool produces a CR that stays " +
				"Pending forever with the cause two objects away",
		},
		{
			name: "a Ready node that does not list this pool is refused",
			pv:   adoptiontest.LegacyPV(), nodes: adoptiontest.OneNode(), pools: onePool(), status: readyButPoolMissing(),
			want: adoption.RefusalPoolNotServing,
			catches: "checking only the Ready condition. Unusable pools stay " +
				"IN status.pools with capacity zeroed, so presence and health are " +
				"two different questions",
		},
		{
			name: "a node lacking the pool's identity label is refused",
			pv:   adoptiontest.LegacyPV(), nodes: nodeWithoutIdentityLabel(), pools: customKeyPool(),
			status: adoptiontest.ReadyStatus(),
			want:   adoption.RefusalNodeIdentityUnresolved,
			catches: "falling back to the node NAME, which is forbidden: " +
				"a custom key exists precisely because node names are not stable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := adoption.Evaluate(tc.pv, tc.nodes, tc.pools, tc.status, nil, nil)
			if tc.want == "" {
				if !got.Adoptable {
					t.Fatalf("want adoptable (catches: %s), got refusal %q: %s",
						tc.catches, got.Refusal, got.Message)
				}
				return
			}
			if got.Adoptable {
				t.Fatalf("want refusal %q (catches: %s), got adoptable", tc.want, tc.catches)
			}
			if got.Refusal != tc.want {
				t.Fatalf("refusal = %q, want %q (catches: %s)", got.Refusal, tc.want, tc.catches)
			}
		})
	}
}

// TestEvaluateResolvesNodeIDFromTheIdentityKeyNotTheNodeName is the
// discriminating fixture for the failure mode. A pool with a
// CUSTOM nodeIdentityKey is the only fixture that separates the two: under
// the default key the node's name and its identity coincide, so an
// implementation reading pv.nodeAffinity's value and one reading the
// pool's key off the Node return the same string and the test proves
// nothing.
func TestEvaluateResolvesNodeIDFromTheIdentityKeyNotTheNodeName(t *testing.T) {
	// Node "worker-07" labelled topology.example.com/rack=rack-b.
	// Pool with nodeIdentityKey: topology.example.com/rack.
	// PV affinity: kubernetes.io/hostname In [worker-07].
	// want: verdict.NodeID == "rack-b", NOT "worker-07".
	nodes := []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: adoptiontest.TestNode,
				Labels: map[string]string{
					"kubernetes.io/hostname":    adoptiontest.TestNode,
					"topology.example.com/rack": "rack-b",
				},
			},
		},
	}

	got := adoption.Evaluate(adoptiontest.LegacyPV(), nodes, customKeyPool(), adoptiontest.ReadyStatus(), nil, nil)
	if !got.Adoptable {
		t.Fatalf("want adoptable, got refusal %q: %s", got.Refusal, got.Message)
	}
	if got.NodeID != "rack-b" {
		t.Fatalf("NodeID = %q, want %q (the pool's identity-key VALUE, not the node name)",
			got.NodeID, "rack-b")
	}
	if got.NodeName != adoptiontest.TestNode {
		t.Fatalf("NodeName = %q, want %q", got.NodeName, adoptiontest.TestNode)
	}
}

// TestEvaluateNamesEveryPoolConsideredOnAContainmentRefusal pins the refusal's
// explicit requirement that the refusal "explain which pools were
// considered". A refusal that says only "no pool matched" is one an
// operator cannot act on.
func TestEvaluateNamesEveryPoolConsideredOnAContainmentRefusal(t *testing.T) {
	// Two pools on the node, at /var/lib/local-volume and /srv/pool-b.
	// PV at /opt/local-path-provisioner/x.
	// want: Message contains both pool NAMES and both PATHS.
	pools := []v1alpha1.LocalVolumePool{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       v1alpha1.LocalVolumePoolSpec{Path: "/var/lib/local-volume"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-b"},
			Spec:       v1alpha1.LocalVolumePoolSpec{Path: "/srv/pool-b"},
		},
	}
	pv := adoptiontest.PVAtPath("/opt/local-path-provisioner/x")

	got := adoption.Evaluate(pv, adoptiontest.OneNode(), pools, adoptiontest.ReadyStatus(), nil, nil)
	if got.Adoptable {
		t.Fatalf("want refused, got adoptable")
	}
	if got.Refusal != adoption.RefusalPathOutsideEveryPool {
		t.Fatalf("refusal = %q, want %q", got.Refusal, adoption.RefusalPathOutsideEveryPool)
	}
	for _, want := range []string{"default", "pool-b", "/var/lib/local-volume", "/srv/pool-b"} {
		if !strings.Contains(got.Message, want) {
			t.Fatalf("message %q does not name %q; every considered "+
				"pool must be named", got.Message, want)
		}
	}
}

func TestRequestedChecksTheAnnotationValue(t *testing.T) {
	pv := &corev1.PersistentVolume{}
	if adoption.Requested(pv) {
		t.Fatalf("an unannotated PV must not read as requested")
	}
	pv.Annotations = map[string]string{adoption.AnnotationAdopt: "false"}
	if adoption.Requested(pv) {
		t.Fatalf("adopt=false must not read as requested")
	}
	pv.Annotations[adoption.AnnotationAdopt] = "true"
	if !adoption.Requested(pv) {
		t.Fatalf("adopt=true must read as requested")
	}
}

func TestAlreadyAdoptedChecksPresenceNotValue(t *testing.T) {
	pv := &corev1.PersistentVolume{}
	if adoption.AlreadyAdopted(pv) {
		t.Fatalf("an unannotated PV must not read as already adopted")
	}
	pv.Annotations = map[string]string{adoption.AnnotationAdoptedAt: ""}
	if !adoption.AlreadyAdopted(pv) {
		t.Fatalf("an empty-valued adopted-at annotation must still read as already adopted")
	}
}
