// SPDX-License-Identifier: Apache-2.0

// Package adoption answers one question, once: is this legacy
// PersistentVolume adoptable, and if not, why.
package adoption

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/pools"
)

// AnnotationAdopt is the annotation that, when set to "true" on a
// PersistentVolume, requests adoption. It is an annotation rather than
// new API surface: trivially scriptable across a selection, and visible
// exactly where an operator inspecting a stuck volume looks.
const AnnotationAdopt = "localvolume.k8s.maxf.dev/adopt"

// AnnotationAdoptedAt is written onto the PV after a successful create
// and is what stops the reconciler acting
// twice. Its presence, not its value, is what matters.
const AnnotationAdoptedAt = "localvolume.k8s.maxf.dev/adopted-at"

// Refusal names why Evaluate refused to adopt a PV. The empty Refusal
// ("") is not a valid refusal reason -- it is reserved for Verdict.Adoptable
// == true, where Refusal is unset.
type Refusal string

const (
	// RefusalNotALocalVolume means the PV carries neither spec.hostPath nor
	// spec.local.
	RefusalNotALocalVolume Refusal = "NotALocalVolume"

	// RefusalNodeAffinityUnresolved means the PV's spec.nodeAffinity does
	// not resolve to EXACTLY one Node in this cluster: none, absent entirely, or
	// more than one.
	RefusalNodeAffinityUnresolved Refusal = "NodeAffinityUnresolved"

	// RefusalNoPoolsOnNode means no LocalVolumePool's nodeSelector
	// selects the resolved node.
	RefusalNoPoolsOnNode Refusal = "NoPoolsOnNode"

	// RefusalPathOutsideEveryPool means the PV's source path lies inside
	// none of the pools serving the resolved node.
	RefusalPathOutsideEveryPool Refusal = "PathOutsideEveryPool"

	// RefusalPoolNotServing means the resolved node has published no
	// LocalVolumeNode, its Ready condition is not True, or the
	// containing pool is absent from status.pools.
	RefusalPoolNotServing Refusal = "PoolNotServing"

	// RefusalNodeIdentityUnresolved means the resolved node carries no
	// value for the containing pool's nodeIdentityKey label. This never
	// falls back to the node's name.
	RefusalNodeIdentityUnresolved Refusal = "NodeIdentityUnresolved"

	// RefusalPathCollision means another PersistentVolume or LocalVolume on
	// the same node names the same directory, one nested inside it or one
	// that contains it. Two LocalVolumes over one directory cannot both own
	// it: deleting either erases the other's data.
	RefusalPathCollision Refusal = "PathCollision"
)

// Verdict is Evaluate's answer for one PersistentVolume.
type Verdict struct {
	// Adoptable is true iff Refusal is unset.
	Adoptable bool
	Refusal   Refusal
	// Message explains the verdict for an operator. On a containment
	// refusal it names every pool considered and its path.
	Message string

	// Path is the PV's source path, read verbatim from spec.hostPath or
	// spec.local. Set whenever it was resolvable, even on a
	// later refusal.
	Path string
	// NodeName is the resolved Node's metadata.name. Set whenever node
	// resolution succeeded, even on a later refusal.
	NodeName string
	// NodeID is the resolved node identity: the value of the containing
	// pool's nodeIdentityKey label on the resolved Node. Only set when Adoptable.
	NodeID string
	// Pool is the containing pool. Only set once containment has
	// succeeded, i.e. from the health check onward.
	Pool *v1alpha1.LocalVolumePool
}

// Requested reports whether this PV asks to be adopted: annotation
// AnnotationAdopt set to exactly "true".
func Requested(pv *corev1.PersistentVolume) bool {
	return pv.GetAnnotations()[AnnotationAdopt] == "true"
}

// AlreadyAdopted reports whether this PV has already been adopted:
// AnnotationAdoptedAt present, regardless of its value. This is what stops the
// reconciler acting on the same PV twice.
func AlreadyAdopted(pv *corev1.PersistentVolume) bool {
	_, ok := pv.GetAnnotations()[AnnotationAdoptedAt]
	return ok
}

// conditionReady is the only condition type LocalVolumeNode carries.
// Keep it local so the controller does not link node filesystem and quota code.
const conditionReady = "Ready"

// Evaluate is the single implementation of "is this legacy PersistentVolume
// adoptable, and if not, why": Resolve, and then whether its directory is its
// own. otherPVs and otherVolumes are every PersistentVolume and LocalVolume in
// the cluster. They may include pv and the LocalVolume named after it, which an
// adoption interrupted before it was recorded on the PV leaves behind.
func Evaluate(
	pv *corev1.PersistentVolume,
	nodes []corev1.Node,
	allPools []v1alpha1.LocalVolumePool,
	nodeStatus map[string]*v1alpha1.LocalVolumeNode,
	otherPVs []corev1.PersistentVolume,
	otherVolumes []v1alpha1.LocalVolume,
) Verdict {
	verdict := Resolve(pv, nodes, allPools, nodeStatus)
	if !verdict.Adoptable {
		return verdict
	}
	collision := FindCollision(pv.Name, verdict.NodeName, verdict.Path,
		otherPVs, otherVolumes, nodes, allPools, UnknownNodeMustMatch)
	if collision == nil {
		return verdict
	}
	return Verdict{
		Refusal:  RefusalPathCollision,
		Message:  collisionMessage(collision, verdict),
		Path:     verdict.Path,
		NodeName: verdict.NodeName,
		Pool:     verdict.Pool,
	}
}

// collisionMessage explains a collision and its remedy, which differs by kind: a
// PersistentVolume object can be deleted on its own, a LocalVolume takes the
// directory with it.
func collisionMessage(c *Collision, verdict Verdict) string {
	where := fmt.Sprintf("on node %q", verdict.NodeName)
	if c.Unresolved != "" {
		where = fmt.Sprintf("possibly on node %q (its node cannot be determined: %s)",
			verdict.NodeName, c.Unresolved)
	}
	remedy := "If that PersistentVolume is stale, set its persistentVolumeReclaimPolicy to Retain " +
		"and then delete it; this volume is adopted within a minute"
	if c.Kind == "LocalVolume" {
		remedy = "Do not delete that LocalVolume to resolve this: deleting it erases the directory"
	}
	return fmt.Sprintf(
		"%s %q names the same directory as %s, or one nested with it, %s. Only one volume can "+
			"own a directory, because deleting either would erase the other's data. %s",
		c.Kind, c.Name, verdict.Path, where, remedy)
}

// Resolve works out where a legacy PersistentVolume's data is and which pool
// would hold it, looking at no other volume. It resolves, in order: the
// source path, the node, the pools serving that
// node, containment within one of them, that pool's health on that node,
// and the node's identity under that pool. Legacy garbage collection shares it,
// so that it and adoption never disagree about which pool a path belongs to.
func Resolve(
	pv *corev1.PersistentVolume,
	nodes []corev1.Node,
	allPools []v1alpha1.LocalVolumePool,
	nodeStatus map[string]*v1alpha1.LocalVolumeNode,
) Verdict {
	path := SourcePath(pv)
	if path == "" {
		return Verdict{
			Refusal: RefusalNotALocalVolume,
			Message: "the PV carries neither spec.hostPath nor spec.local, so it is not " +
				"a legacy local-path-provisioner volume",
		}
	}

	node, err := resolveNode(pv, nodes)
	if err != nil {
		return Verdict{
			Refusal: RefusalNodeAffinityUnresolved,
			Message: err.Error(),
			Path:    path,
		}
	}

	selected := pools.Select(allPools, node.Labels)
	if len(selected) == 0 {
		return Verdict{
			Refusal: RefusalNoPoolsOnNode,
			Message: fmt.Sprintf(
				"no LocalVolumePool's nodeSelector selects node %q", node.Name),
			Path:     path,
			NodeName: node.Name,
		}
	}

	var pool *v1alpha1.LocalVolumePool
	considered := make([]string, 0, len(selected))
	for i := range selected {
		candidate := &selected[i]
		considered = append(considered,
			fmt.Sprintf("%q at %s", candidate.Name, candidate.Spec.Path))
		if pools.PathWithin(candidate.Spec.Path, path) {
			pool = candidate
			break
		}
	}
	if pool == nil {
		return Verdict{
			Refusal: RefusalPathOutsideEveryPool,
			Message: fmt.Sprintf(
				"path %s is not inside any pool serving node %q; considered %s",
				path, node.Name, strings.Join(considered, ", ")),
			Path:     path,
			NodeName: node.Name,
		}
	}

	if reason := poolServing(pool, node, nodeStatus); reason != "" {
		return Verdict{
			Refusal:  RefusalPoolNotServing,
			Message:  reason,
			Path:     path,
			NodeName: node.Name,
			Pool:     pool,
		}
	}

	key := pools.KeyFor(pool)
	nodeID := node.Labels[key]
	if nodeID == "" {
		return Verdict{
			Refusal: RefusalNodeIdentityUnresolved,
			Message: fmt.Sprintf(
				"node %q carries no value for label %q, pool %q's nodeIdentityKey; "+
					"this is never resolved from the node's name",
				node.Name, key, pool.Name),
			Path:     path,
			NodeName: node.Name,
			Pool:     pool,
		}
	}

	return Verdict{
		Adoptable: true,
		Path:      path,
		NodeName:  node.Name,
		NodeID:    nodeID,
		Pool:      pool,
	}
}

// SourcePath returns the directory a legacy PersistentVolume points at,
// read verbatim from spec.hostPath or spec.local -- never a reconstruction,
// because upstream's pathPattern is configurable.
func SourcePath(pv *corev1.PersistentVolume) string {
	if pv.Spec.HostPath != nil {
		return pv.Spec.HostPath.Path
	}
	if pv.Spec.Local != nil {
		return pv.Spec.Local.Path
	}
	return ""
}

// resolveNode finds the one node this PV's affinity selects.
func resolveNode(pv *corev1.PersistentVolume, nodes []corev1.Node) (*corev1.Node, error) {
	names, err := nodesOfPV(pv, nodes)
	if err != nil {
		return nil, err
	}
	switch len(names) {
	case 1:
		at := slices.IndexFunc(nodes, func(n corev1.Node) bool { return n.Name == names[0] })
		return &nodes[at], nil
	case 0:
		return nil, fmt.Errorf("the PV's spec.nodeAffinity matches no node in this cluster")
	default:
		return nil, fmt.Errorf("the PV's spec.nodeAffinity matches %d nodes (%s); a local "+
			"volume exists on exactly one disk, so this cannot be resolved by choosing",
			len(names), strings.Join(names, ", "))
	}
}

// nodesOfPV lists, sorted, the Nodes this PV's affinity selects. An error means the
// affinity selects nothing in particular.
func nodesOfPV(pv *corev1.PersistentVolume, nodes []corev1.Node) ([]string, error) {
	if pv.Spec.NodeAffinity == nil {
		return nil, fmt.Errorf("the PV declares no spec.nodeAffinity, so there is no way " +
			"to tell which node holds its data")
	}
	// Required == nil is checked SEPARATELY from, and before,
	// nodeaffinity.NewNodeSelector: that call dereferences its argument
	// without a nil check and panics on a nil *NodeSelector (measured
	// against k8s.io/component-helpers v0.36.2). This branch
	// is therefore load-bearing, not defensive noise -- removing it as
	// apparently-redundant would let a PV with `nodeAffinity: {}` (a
	// shape the apiserver accepts; only a live cluster's admission
	// rejects a bare Required-less block, and lv-preflight reads
	// arbitrary YAML, not just live objects) panic the reconcile loop.
	if pv.Spec.NodeAffinity.Required == nil {
		return nil, fmt.Errorf("the PV's spec.nodeAffinity carries no required term, so " +
			"there is no way to tell which node holds its data")
	}
	selector, err := nodeaffinity.NewNodeSelector(pv.Spec.NodeAffinity.Required)
	if err != nil {
		return nil, fmt.Errorf("the PV's spec.nodeAffinity is not a valid node selector: %w", err)
	}

	var names []string
	for i := range nodes {
		if selector.Match(&nodes[i]) {
			names = append(names, nodes[i].Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// poolServing decides that a pool is usable on a node only when
// ALL THREE hold -- a published LocalVolumeNode, a True Ready condition,
// and the pool present in status.pools. Unusable pools are deliberately kept in
// status.pools with their capacity zeroed, so presence and health are different
// questions and neither substitutes for the other.
func poolServing(
	pool *v1alpha1.LocalVolumePool, node *corev1.Node, nodeStatus map[string]*v1alpha1.LocalVolumeNode,
) string {
	observed := nodeStatus[node.Name]
	if observed == nil {
		return fmt.Sprintf("node %q has published no LocalVolumeNode status", node.Name)
	}

	ready := meta.FindStatusCondition(observed.Status.Conditions, conditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		reason, message := "NoReadyCondition", "the node agent has not reported readiness yet"
		if ready != nil {
			reason, message = ready.Reason, ready.Message
		}
		return fmt.Sprintf("node %q is not ready to serve volumes (%s): %s",
			node.Name, reason, message)
	}

	for _, ps := range observed.Status.Pools {
		if ps.Name == pool.Name {
			return ""
		}
	}
	return fmt.Sprintf(
		"node %q is Ready but does not list pool %q in status.pools",
		node.Name, pool.Name)
}
