// SPDX-License-Identifier: Apache-2.0

// Package legacygc takes over the cleanup that used to belong to
// rancher/local-path-provisioner, so it can be removed on day one without
// stranding its PersistentVolumes in Released forever.
package legacygc

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	"github.com/uubk/local-volume-csi/api/v1alpha1"
	"github.com/uubk/local-volume-csi/internal/policy/adoption"
)

// AnnotationProvisionedBy is Kubernetes' own marker recording which
// provisioner created a dynamically provisioned PersistentVolume.
const AnnotationProvisionedBy = "pv.kubernetes.io/provisioned-by"

// ProvisionerLocalPath is upstream local-path-provisioner's name, and a stable
// marker rather than an accident: a CSI driver name cannot contain "/", so this
// value can never be ours.
const ProvisionerLocalPath = "rancher.io/local-path"

// AnnotationCollectingAt is written onto the PersistentVolume AFTER its cleanup
// record exists, and separates "never started" from "a record was created" once
// that record is gone.
const AnnotationCollectingAt = "localvolume.k8s.maxf.dev/legacy-collecting-at"

// Collecting reports whether cleanup has already been started for this PV.
// Presence, not value, is what matters -- the same contract
// internal/policy/adoption's AnnotationAdoptedAt has.
func Collecting(pv *corev1.PersistentVolume) bool {
	_, ok := pv.GetAnnotations()[AnnotationCollectingAt]
	return ok
}

// Released reports whether a cleanup record has reported its teardown complete and
// is waiting for this package to finish it: a cleanup record, deletion requested,
// status.releasedAt set.
func Released(existing *v1alpha1.LocalVolume) bool {
	return existing != nil && existing.Spec.LegacyCleanup &&
		existing.Status.ReleasedAt != nil && !existing.DeletionTimestamp.IsZero()
}

// Disposition is what to DO about one PersistentVolume.
type Disposition string

const (
	// DispositionIgnore means the PV is not this package's business.
	// Silent by design: a Warning event on every PersistentVolume in the
	// cluster that we do not own would be noise an operator learns to
	// filter out, which is how a real refusal gets missed.
	DispositionIgnore Disposition = "Ignore"

	// DispositionRefuse means the PV IS ours -- upstream's annotation,
	// Released, Delete policy -- and we cannot clean it. An operator
	// needs to know, so this is evented and counted.
	DispositionRefuse Disposition = "Refuse"

	// DispositionClean means create the cleanup record and proceed.
	DispositionClean Disposition = "Clean"

	// DispositionFinish means the cleanup record is PRESENT and has reported its
	// teardown complete, so the PersistentVolume can go and then the record's
	// finalizer can come off, in that order. Returned BEFORE the Ours gate: a record
	// whose PV was flipped to Retain mid-collection still finishes.
	DispositionFinish Disposition = "Finish"
)

// Refusal names why a PV that IS ours cannot be cleaned. adoption's
// refusals are carried through verbatim by string conversion so the
// reason an operator reads is the same word in both subsystems.
type Refusal string

const (
	// RefusalAdopted means a LocalVolume already describes this PV and it
	// is not one of ours. The interlock, and the one whose failure mode
	// is deleting migrated production data.
	RefusalAdopted Refusal = "Adopted"

	// RefusalPolicyRetain means the containing pool's legacyGCPolicy is
	// Retain, which is the default. Not a fault: it is the shipped
	// configuration, which is why Notify returns false for it.
	RefusalPolicyRetain Refusal = "PolicyRetain"

	// RefusalPathCollision means another PersistentVolume or LocalVolume resolves to
	// the same node and path, so the directory this PV names is not exclusively its
	// own.
	RefusalPathCollision = Refusal(adoption.RefusalPathCollision)

	// RefusalRecordVanished means the PV carries AnnotationCollectingAt but its cleanup
	// record is GONE without having reported completion: an admin cleared the
	// node-cleanup finalizer by hand, or an older node agent removed it itself.
	// Deleting the PV on the strength of that absence would leave the directory on disk
	// with nothing naming it, so this refuses instead, with both remedies in the
	// message. No requeue: both remedies are PV writes the watch sees.
	RefusalRecordVanished Refusal = "RecordVanished"
)

// Verdict is Evaluate's answer for one PersistentVolume.
type Verdict struct {
	Disposition Disposition
	Refusal     Refusal
	Message     string

	// Path is the PV's source path, read verbatim from spec.hostPath or spec.local.
	// Never reconstructed: upstream's pathPattern is configurable, so a reconstructed
	// path names a directory that does not exist.
	Path string
	// NodeID is the resolved node identity under the containing pool's
	// nodeIdentityKey, not the Kubernetes node name. Set on DispositionClean and
	// RefusalPolicyRetain, where the PV was fully adoptable, and on DispositionFinish,
	// where it is copied from the cleanup record rather than resolved.
	NodeID string
	// NodeName is the resolved Node's metadata.name, carried separately from NodeID
	// because it survives refusals that NodeID does not. The burn-down gauge labels on
	// this one: a backlog broken down by a node column that is empty for the two
	// commonest refusals tells an operator nothing.
	NodeName string
	// Pool is the containing pool. Nil unless containment succeeded.
	Pool *v1alpha1.LocalVolumePool
}

// Notify reports whether a refusal deserves a Warning event on the PV.
func Notify(r Refusal) bool { return r != RefusalPolicyRetain }

// Ours reports whether this PV is one this package claims responsibility for.
func Ours(pv *corev1.PersistentVolume) bool {
	return pv.GetAnnotations()[AnnotationProvisionedBy] == ProvisionerLocalPath &&
		pv.Status.Phase == corev1.VolumeReleased &&
		pv.Spec.PersistentVolumeReclaimPolicy == corev1.PersistentVolumeReclaimDelete &&
		pv.DeletionTimestamp.IsZero()
}

// Evaluate decides what to do about one legacy PersistentVolume.
func Evaluate(
	pv *corev1.PersistentVolume,
	existing *v1alpha1.LocalVolume,
	nodes []corev1.Node,
	allPools []v1alpha1.LocalVolumePool,
	nodeStatus map[string]*v1alpha1.LocalVolumeNode,
	otherPVs []corev1.PersistentVolume,
	otherVolumes []v1alpha1.LocalVolume,
) Verdict {
	// A released record finishes FIRST, ahead of Ours: a PV flipped to Retain
	// mid-collection must still release its record, whose job is done and whose
	// finalizer would otherwise hold forever, while the PV itself is left alone.
	if Released(existing) {
		return Verdict{
			Disposition: DispositionFinish,
			Message: "the cleanup record reports its directory removed; deleting the stranded " +
				"PersistentVolume, then removing the record's finalizer",
			Path:   existing.Spec.Path,
			NodeID: existing.Spec.NodeID,
		}
	}

	if !Ours(pv) {
		return Verdict{Disposition: DispositionIgnore}
	}

	// The record being gone must not be read as "the directory is gone" — an inference
	// an admin clearing the finalizer by hand also produces. The only legitimate
	// completion leaves the record PRESENT with its signal until this package removes
	// the finalizer. A missing record may reflect manual removal or an older
	// agent; deleting the PV could lose the only reference to data still on disk.
	if existing == nil && Collecting(pv) {
		return Verdict{
			Disposition: DispositionRefuse,
			Refusal:     RefusalRecordVanished,
			Message: fmt.Sprintf(
				"PersistentVolume %s carries %s but its cleanup record is gone without reporting "+
					"its directory removed (status.releasedAt): the node-cleanup finalizer was cleared by "+
					"hand, or by a node agent that predates node-signalled completion, or the record "+
					"was finished while this PersistentVolume's reclaimPolicy read Retain and it has "+
					"since been flipped back to Delete. The directory may still be on disk. Either "+
					"remove the %s annotation to have legacy GC start over "+
					"(safe: teardown tolerates an absent directory), or delete this PersistentVolume "+
					"yourself once you have confirmed the directory is gone",
				pv.Name, AnnotationCollectingAt, AnnotationCollectingAt),
		}
	}

	// OUR OWN RECORD, already in flight: short-circuit, skipping BOTH the resolution
	// below and the policy gate. Re-evaluating a record already created would let a
	// pool edit or a policy flip strand a half-finished cleanup — an operator setting
	// legacyGCPolicy back to Retain mid-collection would get a refusal on a record
	// whose directory is already half removed, and nothing would finish it.
	if existing != nil && existing.Spec.LegacyCleanup {
		return Verdict{
			Disposition: DispositionClean,
			Message:     "resuming an in-flight legacy collection",
			Path:        existing.Spec.Path,
			NodeID:      existing.Spec.NodeID,
		}
	}

	// THE INTERLOCK, and it runs before resolution because it is the only gate whose
	// failure destroys data: an adopted volume's directory is data this driver accounts
	// for, and deleting it is silent loss on exactly the volumes carrying migrated
	// production data.
	if existing != nil && !existing.Spec.LegacyCleanup {
		return Verdict{
			Disposition: DispositionRefuse,
			Refusal:     RefusalAdopted,
			Message: fmt.Sprintf(
				"LocalVolume %q already describes this PersistentVolume and is not a "+
					"legacy-GC cleanup record (provenance %q, phase %q), so its directory "+
					"is data this driver is accounting for. Refusing to collect it. If this "+
					"volume really is finished with, delete the LocalVolume first -- that is "+
					"the explicit destroy-this-data action",
				existing.Name, existing.Spec.Provenance, existing.Status.Phase),
		}
	}

	// Resolution is adoption's, in full and unmodified. Sharing it is
	// what stops GC and adoption ever disagreeing about which pool a
	// legacy path belongs to -- and RefusalPathOutsideEveryPool IS
	// The containment check, already written and already tested.
	verdict := adoption.Resolve(pv, nodes, allPools, nodeStatus)
	if !verdict.Adoptable {
		message := verdict.Message
		if verdict.Refusal == adoption.RefusalPathOutsideEveryPool {
			// PathOutsideEveryPool is the expected refusal here rather than an
			// exceptional one: a stock upstream install puts its data on the node's root
			// filesystem, which can host no LocalVolumePool, so that population can be
			// neither adopted nor collected. adoption's own text is wrapped rather than
			// replaced, because it names every pool considered — which is what tells an
			// operator this is that case rather than a misconfigured pool.
			message = fmt.Sprintf(
				"this is legacy GC's EXPECTED outcome, not a fault: a stock upstream "+
					"local-path-provisioner install puts "+
					"its data on the node's root filesystem (ext4 at "+
					"/opt/local-path-provisioner by default), which can host no "+
					"LocalVolumePool -- so this volume can be neither adopted nor "+
					"collected. %s",
				verdict.Message)
		}
		return Verdict{
			Disposition: DispositionRefuse,
			Refusal:     Refusal(verdict.Refusal),
			Message:     message,
			Path:        verdict.Path,
			NodeName:    verdict.NodeName,
			Pool:        verdict.Pool,
		}
	}

	// Cheap, because the collector already Lists everything this needs.
	if message := CollidesAt(
		verdict.NodeName, verdict.Path, pv.Name,
		otherPVs, otherVolumes, nodes, allPools,
	); message != "" {
		return Verdict{
			Disposition: DispositionRefuse,
			Refusal:     RefusalPathCollision,
			Message:     message,
			Path:        verdict.Path,
			NodeName:    verdict.NodeName,
			Pool:        verdict.Pool,
		}
	}

	// Read from the pool that actually contains the path, which
	// is why it is read here and not from any pool on the node.
	if verdict.Pool.Spec.LegacyGCPolicy != v1alpha1.LegacyGCDelete {
		return Verdict{
			Disposition: DispositionRefuse,
			Refusal:     RefusalPolicyRetain,
			Message: fmt.Sprintf(
				"pool %q has legacyGCPolicy %q, so this stranded PersistentVolume is held "+
					"and its directory %s is left alone. Set legacyGCPolicy: Delete on that "+
					"pool to let this driver collect it",
				verdict.Pool.Name, verdict.Pool.Spec.LegacyGCPolicy, verdict.Path),
			Path:     verdict.Path,
			NodeID:   verdict.NodeID,
			NodeName: verdict.NodeName,
			Pool:     verdict.Pool,
		}
	}

	return Verdict{
		Disposition: DispositionClean,
		Message: fmt.Sprintf("collecting %s on node %q under pool %q",
			verdict.Path, verdict.NodeID, verdict.Pool.Name),
		Path:     verdict.Path,
		NodeID:   verdict.NodeID,
		NodeName: verdict.NodeName,
		Pool:     verdict.Pool,
	}
}

// CollidesAt reports the PersistentVolume or LocalVolume, if any, whose directory
// overlaps path on the named node, as an operator-facing message. Empty means none.
// Exported for internal/controller/legacygc's Reconciler, which re-runs this exact
// check against freshly (uncached) listed data immediately before committing to
// collection, narrowing the same race Evaluate's own cached-read call already guards
// against.
//
// Collection ends in os.RemoveAll, so an object whose node is unknown collides.
func CollidesAt(
	nodeName, path, pvName string,
	otherPVs []corev1.PersistentVolume,
	otherVolumes []v1alpha1.LocalVolume,
	nodes []corev1.Node,
	allPools []v1alpha1.LocalVolumePool,
) string {
	c := adoption.FindCollision(pvName, nodeName, path,
		otherPVs, otherVolumes, nodes, allPools, adoption.UnknownNodeCollides)
	if c == nil {
		return ""
	}
	if c.Unresolved != "" {
		return fmt.Sprintf(
			"%s %q's directory collides with this PersistentVolume's path (%s), but its node "+
				"could not be confirmed different (%s), so this driver cannot rule out that they "+
				"are the same node. Refusing rather than risking deletion of another volume's "+
				"directory -- os.RemoveAll on a colliding path is exactly the failure mode this "+
				"interlock exists to prevent. Resolve the ambiguity -- the node identity, or the "+
				"duplicate path -- before enabling collection",
			c.Kind, c.Name, path, c.Unresolved)
	}
	return fmt.Sprintf(
		"%s %q resolves to the same node and path (%s on %s) as this PersistentVolume, "+
			"so collecting this one would remove a directory another object still names. "+
			"Upstream's pathPattern is configurable and its documented example is not "+
			"PV-unique, and its FailedDeleteThreshold abandons PVs in Released forever, "+
			"so a stale PV can outlive a recreated claim at the same path. Resolve the "+
			"duplicate before enabling collection",
		c.Kind, c.Name, path, nodeName)
}
