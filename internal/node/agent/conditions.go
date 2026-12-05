// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"

	"github.com/uubk/local-volume-csi/internal/linux/quota"
)

// ConditionReady is the only condition type the node agent writes. There is
// deliberately no QuotaSupported condition: it would read True on every
// healthy node forever, and the reason below already names the fault.
const ConditionReady = "Ready"

// ConditionInodeCapacityOversubscribed warns that the sum of inode limits
// on a filesystem exceeds what it is estimated to deliver. Warning only:
// it never blocks provisioning.
const ConditionInodeCapacityOversubscribed = "InodeCapacityOversubscribed"

// ConditionCapacityCritical is the durable signal on the
// node: True while any pool's filesystem is at or above that pool's
// highWaterPercent on either axis (blocks or inodes). Stateless and
// level-triggered by design: the taint carries
// the hysteresis and the dwell, and lives on the Node, written by the
// controller; this condition answers "is any pool at or above the line
// NOW" on the object an operator describes.
const ConditionCapacityCritical = "CapacityCritical"

const (
	// ReasonSumOfLimitsExceedsEstimate is the reason string.
	ReasonSumOfLimitsExceedsEstimate = "SumOfLimitsExceedsEstimate"

	// ReasonWithinEstimate is the negative case: pools WERE inspected and
	// their sum does not exceed the estimate. The condition is written
	// in this state rather than only when it fires, so an operator can
	// tell "evaluated and fine" from "never evaluated" -- the same
	// distinction the STATUS column is built around.
	ReasonWithinEstimate = "WithinEstimate"

	// ReasonNotEvaluated pairs with metav1.ConditionUnknown. It marks the
	// three observe() return paths reached before any pool is inspected
	// -- an IdentityKeyFor conflict, a ResolveIdentity fault, or a
	// confirmed duplicate identity -- where there is no comparison to
	// report as either true or false.
	ReasonNotEvaluated = "NotEvaluated"

	// ReasonAboveHighWater: at least one pool is at or above its high
	// water mark; the message names each such pool, its percent and axis.
	ReasonAboveHighWater = "AboveHighWater"
	// ReasonBelowHighWater: every evaluated pool is below its high water
	// mark. Written rather than omitted, for ReasonWithinEstimate's
	// reason. ReasonNotEvaluated (Unknown) covers the paths before
	// inspection, as for the inode condition.
	ReasonBelowHighWater = "BelowHighWater"
)

// Ready reasons. Each names a specific fault with a specific remedy — the
// point of not collapsing them is that an operator reads the reason and
// knows what to do.
const (
	ReasonReady = "Ready"

	// These five are quota's to name — it stamps them on UnsupportedError,
	// and a second literal here would drift. The doc comments explaining
	// each remedy stay, because this is where the driver reads them.

	// ReasonNotXFS: the pool path does not resolve to an XFS filesystem.
	ReasonNotXFS = quota.ReasonNotXFS

	// ReasonQuotaAccountingDisabled: accounting is mount-time only, so the
	// remedy is a remount and in practice a node drain.
	ReasonQuotaAccountingDisabled = quota.ReasonQuotaAccountingDisabled

	// ReasonQuotaEnforcementDisabled: enforcement toggles at runtime with
	// no remount. Never collapse this into the reason above.
	ReasonQuotaEnforcementDisabled = quota.ReasonQuotaEnforcementDisabled

	// ReasonPoolPathMissing: the path does not exist and the agent did not
	// create it, because its parent is not the mount point of an XFS
	// filesystem with project quotas. The usual cause is that the intended
	// filesystem failed to mount.
	ReasonPoolPathMissing = quota.ReasonPoolPathMissing

	// ReasonPoolRootLost: the path does not exist, but this node has had it
	// before or has volumes assigned under it. The agent does not recreate
	// it: an empty root would hide a wrong disk or lost data.
	ReasonPoolRootLost = "PoolRootLost"

	ReasonPoolPathNotADirectory = quota.ReasonPoolPathNotADirectory

	// ReasonPoolPathInsecureMode is the 0700 root:root
	// requirement, which nothing enforced until recently. Delegated
	// rather than restated: two independent lists of the same words
	// drift silently.
	ReasonPoolPathInsecureMode = quota.ReasonPoolPathInsecureMode

	// ReasonDuplicateNodeIdentity: another Node carries the same identity
	// value. Both agents would claim the same volumes against different
	// disks.
	ReasonDuplicateNodeIdentity = "DuplicateNodeIdentity"

	// ReasonNodeIdentityUnresolved: this Node has no value for the pool's
	// nodeIdentityKey. Falling back to the node name is deliberately not
	// done — a custom key exists precisely because node names are not
	// stable here.
	ReasonNodeIdentityUnresolved = "NodeIdentityUnresolved"

	// ReasonConflictingNodeIdentityKey: two pools assigned to this node
	// name different identity keys, so the agent has two candidate
	// identities and no basis for choosing.
	ReasonConflictingNodeIdentityKey = "ConflictingNodeIdentityKey"

	// ReasonInternalError is the catch-all. Anything landing here is a
	// fault we did not anticipate, which is worth noticing.
	ReasonInternalError = "InternalError"
)

// IdentityError is a fault that already knows which reason it maps to.
type IdentityError struct {
	Reason  string
	Message string
}

func (e *IdentityError) Error() string { return e.Message }

// PoolRootLostError reports a pool root the agent refused to recreate.
type PoolRootLostError struct {
	Message string
}

func (e *PoolRootLostError) Error() string { return e.Message }

// ReasonForError maps a fault onto the Ready reason an operator will read.
func ReasonForError(err error) string {
	if err == nil {
		return ReasonReady
	}

	var identityErr *IdentityError
	if errors.As(err, &identityErr) {
		return identityErr.Reason
	}

	var lostErr *PoolRootLostError
	if errors.As(err, &lostErr) {
		return ReasonPoolRootLost
	}

	if reason := quota.ReasonFor(err); reason != "" {
		return reason
	}
	return ReasonInternalError
}

// Reason strings for the Ready condition on a LocalVolume.
const (
	// ReasonProvisioned is the healthy state: directory, stamp and limits
	// all agree with the CR.
	ReasonProvisioned = "Provisioned"

	// ReasonPending means no agent has acted yet.
	ReasonPending = "Pending"

	// ReasonReleasing means teardown is under way: the directory is being
	// removed and the project ID released. Deliberately distinct from
	// ReasonPending, whose meaning — no agent has acted yet — is the
	// opposite.
	ReasonReleasing = "Releasing"

	// ReasonReleased means a legacy-GC cleanup record's teardown is DONE on
	// this node -- directory and descriptor removed, limits cleared --
	// and the record now waits for the controller's legacy GC to delete
	// the stranded PersistentVolume and remove the node-cleanup
	// finalizer. Written with status.releasedAt, on cleanup
	// records only: an ordinary volume's finalizer removal is itself the
	// signal DeleteVolume waits on, and nothing acts automatically on its
	// absence.
	ReasonReleased = "Released"

	// ReasonProjectIDCollision means FS_IOC_FSGETXATTR disagrees with
	// status.projectID. Terminal: re-stamping would silently overwrite
	// whatever else owns that ID.
	ReasonProjectIDCollision = "ProjectIDCollision"

	// ReasonDirectoryKept is an event reason only, never a condition's: a
	// deleted volume's directory was left on disk because it carries a
	// project ID that is not this volume's, so what is in it is not this
	// volume's to erase.
	ReasonDirectoryKept = "DirectoryKept"

	// ReasonVolumeDataMissing means a volume's directory is gone: a volume
	// of any provenance that was provisioned before, or an ADOPTED volume
	// that never was, since adoption never creates data and the tenant's
	// tree is already at spec.path from the moment the CR exists. Terminal:
	// recreating it would present empty storage to a workload that
	// expects its data, which for a database is materially worse than
	// failing to mount.
	ReasonVolumeDataMissing = "VolumeDataMissing"

	// ReasonStampStalled means an adoption walk made no progress at all
	// in one whole slice budget (LocalVolumePool.spec.adoption.stampBudgetSeconds):
	// the fast-forward to status.stampCursor consumed the slice by
	// itself, so no entry past the cursor was ever reached. Every later
	// slice would do the same thing, which is why this reports rather
	// than requeueing at StampSliceRequeue.
	ReasonStampStalled = "StampStalled"

	// ReasonProjectIDRangeExhausted means the pool's range holds no free
	// ID: each is held by a LocalVolume on this node or by files no
	// LocalVolume describes. NOT terminal — removing either frees one.
	ReasonProjectIDRangeExhausted = "ProjectIDRangeExhausted"

	// ReasonFilesystemError means a filesystem or quota call failed.
	ReasonFilesystemError = "FilesystemError"

	// ReasonPoolNotFound means spec.poolName names no pool this node
	// hosts. Not terminal: the pool may yet be created or the node
	// relabelled.
	ReasonPoolNotFound = "PoolNotFound"

	// ReasonVolumePathOutsidePool means spec.path does not lie inside the
	// path of the pool it names. The agent runs as root and spec.path is
	// what reaches os.Chmod(0777) and os.RemoveAll, so a path outside the
	// pool is refused before either happens.
	ReasonVolumePathOutsidePool = "VolumePathOutsidePool"

	// ReasonEnforcementRefused means spec.quotaMode asks for Enforce and
	// the node declined to apply it, because the volume's live usage
	// exceeds what would be applied or because its adoption walk has not
	// finished.
	ReasonEnforcementRefused = "EnforcementRefused"

	// ReasonStamping is the adoption walk in progress. Reported usage is
	// incomplete while it holds and must not drive enforcement decisions.
	ReasonStamping = "Stamping"
)

// FinalizerNodeCleanup holds a LocalVolume until the owning node's agent
// has removed the directory and released the project ID. If the node is
// unreachable, deletion blocks — deliberately, in contrast to upstream's
// silent success.
const FinalizerNodeCleanup = "localvolume.k8s.maxf.dev/node-cleanup"

// LabelExceedsRequest mirrors status.exceedsRequest so operators can select the
// preflight work list server-side with a label selector.
const LabelExceedsRequest = "localvolume.k8s.maxf.dev/exceeds-request"

// exceedsRequestValue is the label's value while status.exceedsRequest is true.
// The label is absent otherwise.
const exceedsRequestValue = "true"
