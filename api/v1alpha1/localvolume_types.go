// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VolumePhase is used to keep track of a volume's lifecycle (because we cannot simply stash everything in a PV object
// because the lifecycle is different). The node agent writes it on every reconcile; the one exception is Orphaned,
// which the controller writes because an orphaned volume has no node agent.
// +kubebuilder:validation:Enum=Pending;Stamping;Ready;Failed;Releasing;Orphaned;Retained
type VolumePhase string

const (
	// VolumePhasePending means the node agent has not finished provisioning
	// the volume: it has not run yet, or it is retrying a recoverable error.
	// The Ready condition indicates the exact cause
	VolumePhasePending VolumePhase = "Pending"

	// VolumePhaseStamping means an adopted volume's existing files are still
	// being assigned to its project ID. Reported usage is incomplete until the
	// walk finishes and the phase becomes Ready.
	VolumePhaseStamping VolumePhase = "Stamping"

	// VolumePhaseReady means the directory exists, the project ID is stamped
	// and the limits selected by quotaMode are applied. The volume is ready to be used.
	VolumePhaseReady VolumePhase = "Ready"

	// VolumePhaseFailed means an error that waiting cannot fix: a project ID
	// collision, a missing data directory, or a path outside the pool. The
	// node agent does not retry a Failed volume, you can only delete it.
	// Deleting it after a project ID collision leaves the directory in place.
	VolumePhaseFailed VolumePhase = "Failed"

	// VolumePhaseReleasing means deletion was requested and the node agent is
	// removing the directory and releasing the project ID.
	VolumePhaseReleasing VolumePhase = "Releasing"

	// VolumePhaseOrphaned means no Node currently carries this volume's
	// identity. The volume is held until either the node returns or an
	// admin manually deletes it.
	VolumePhaseOrphaned VolumePhase = "Orphaned"

	// VolumePhaseRetained means the volume's PersistentVolume is Released and
	// nothing will delete it, usually because its reclaimPolicy is Retain.
	// The data is kept and can be rebound with a new PV in which case this will move back to Ready.
	VolumePhaseRetained VolumePhase = "Retained"
)

// Provenance records where a volume came from. We need to know this to properly support adopting existing volumes
// +kubebuilder:validation:Enum=Native;Adopted
type Provenance string

const (
	// ProvenanceNative marks a volume this driver provisioned through CSI.
	ProvenanceNative Provenance = "Native"

	// ProvenanceAdopted marks a volume taken over from an existing directory,
	// typically a local-path-provisioner volume, by annotating its PV.
	ProvenanceAdopted Provenance = "Adopted"
)

// ClaimRef identifies a PersistentVolumeClaim. It is a snapshot taken when
// the volume was bound, not a live lookup, so it survives the PV being
// deleted.
type ClaimRef struct {
	// Namespace of the claim.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// Name of the claim.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// UID of the claim, when it was known at snapshot time.
	// +optional
	UID string `json:"uid,omitempty"`
}

// MinLength=1 on ClaimRef.Namespace/Name rather than `required`: neither json
// tag has omitempty, so `required` alone would accept an empty namespace. Kept
// free-floating so controller-gen does not fold it into ClaimRef's schema.

// ClaimSnapshot is a full copy of a PersistentVolumeClaim, captured by the
// migration swap before the old claim is deleted and recreated verbatim once
// the replacement PV exists.
type ClaimSnapshot struct {
	// Namespace of the captured claim.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// Name of the captured claim.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// UID of the captured claim. The controller deletes that claim only while
	// it still carries this UID, so a claim recreated under the same name is
	// never deleted by mistake; the swap stops with a ForeignClaim event
	// instead.
	// +kubebuilder:validation:MinLength=1
	UID string `json:"uid"`
	// Labels the captured claim carried, replayed unchanged.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// Annotations the captured claim carried, replayed unchanged.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
	// Spec is the captured claim spec. volumeName is overwritten at replay
	// time to name the replacement PV; everything else is replayed as
	// captured.
	Spec corev1.PersistentVolumeClaimSpec `json:"spec"`
}

// SwapSpec records a migration swap: the legacy PV and PVC of an adopted
// volume being replaced by this driver's own CSI objects. The controller
// writes it when it sees the localvolume.k8s.maxf.dev/swap annotation on the
// legacy PV and infers progress from the PV and PVC it observes; there is no
// step counter. Clearing the whole block abandons the swap.
type SwapSpec struct {
	// RequestedAt is when the controller captured the swap request.
	RequestedAt metav1.Time `json:"requestedAt"`

	// FormerPVUID is the UID of the legacy PersistentVolume being replaced.
	// The controller deletes that PV only while it still carries this UID, so
	// a PV recreated under the same name is never deleted by mistake.
	// +optional
	FormerPVUID string `json:"formerPVUID,omitempty"`

	// ReclaimPolicy is the reclaim policy the replacement PV will carry, read
	// from the captured claim's StorageClass at capture time (Delete when the
	// class sets none). Editing the class mid-swap does not change it.
	// +optional
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`

	// Claim is the captured PersistentVolumeClaim, replayed once the
	// replacement PV exists. Cleared when the swap completes.
	// +optional
	Claim *ClaimSnapshot `json:"claim,omitempty"`

	// CompletedAt is set when the swap has finished. A swap with completedAt
	// set is inert: it no longer blocks deleting the LocalVolume.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// LocalVolumeSpec is the desired state of one volume. The controller writes
// it at CreateVolume or adoption. Afterwards only requestedBytes, quotaMode,
// claim, inodeLimitPerGiB and swap change.
// +kubebuilder:validation:XValidation:rule="self.path.startsWith('/')",message="path must be absolute"
type LocalVolumeSpec struct {
	// NodeID is the identity of the node holding the data: the value of the
	// pool's nodeIdentityKey label on that Node. Equal to the Node name under
	// the default key, kubernetes.io/hostname. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeID is immutable; a volume cannot move between nodes"
	NodeID string `json:"nodeID"`

	// PoolName is the LocalVolumePool this volume belongs to. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="poolName is immutable"
	PoolName string `json:"poolName"`

	// Path is the absolute host path of the volume directory. For a native
	// volume it is <pool path>/<volume name>; an adopted volume keeps the
	// directory its legacy PV pointed at. Must lie inside the pool's path.
	// Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="path is immutable"
	Path string `json:"path"`

	// RequestedBytes is the volume's size: the block hard limit applied under
	// quotaMode Enforce, and the capacity reported to kubelet. Mutable;
	// volume expansion raises it.
	// +kubebuilder:validation:Minimum=1
	RequestedBytes int64 `json:"requestedBytes"`

	// OvercommitPercent divides what the volume books against the pool:
	// reservationBytes = requestedBytes * 100 / overcommitPercent. It never
	// changes the hard limit, which is always requestedBytes. 100 books the
	// full size; 400 books a quarter of it. Defaults to 100.
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:default=100
	// +optional
	OvercommitPercent int32 `json:"overcommitPercent,omitempty"`

	// QuotaMode is whether the limits are enforced. Enforce applies the block
	// and inode hard limits. Account stamps the project ID and reports usage
	// but leaves both limits at zero, so the volume is unbounded. Native
	// volumes take the pool's defaultQuotaMode; adopted volumes start in
	// Account, and moving one to Enforce is admitted only once its usage fits
	// under its limits. Defaults to Enforce.
	// +kubebuilder:default=Enforce
	// +optional
	QuotaMode QuotaMode `json:"quotaMode,omitempty"`

	// Provenance records whether this driver created the volume (Native) or
	// took over an existing directory (Adopted). Defaults to Native.
	// Immutable.
	// +kubebuilder:default=Native
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="provenance is immutable; a volume cannot change where it came from"
	// +optional
	Provenance Provenance `json:"provenance,omitempty"`

	// LegacyCleanup marks this object as a cleanup record created by legacy
	// garbage collection, not a volume to serve: the node agent never
	// provisions it, and deleting it runs the same directory teardown an
	// ordinary volume gets. Defaults to false. Immutable.
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="legacyCleanup is immutable"
	// +optional
	LegacyCleanup bool `json:"legacyCleanup"`

	// Claim is the PersistentVolumeClaim this volume backs, recorded at
	// CreateVolume and updated by the controller when a retained volume is
	// rebound to a new claim. Unset until the volume is bound.
	// +optional
	Claim *ClaimRef `json:"claim,omitempty"`

	// InodeLimitPerGiB overrides the pool's inode ratio for this volume,
	// clamped by the pool's maxInodeLimitPerGiB. Set from the StorageClass
	// parameter of the same name. Defaults to 0, which uses the pool's
	// ratio.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	InodeLimitPerGiB int64 `json:"inodeLimitPerGiB,omitempty"`

	// Swap is present while a migration swap is in progress or after it has
	// completed, and absent otherwise. Written by the controller.
	// +optional
	Swap *SwapSpec `json:"swap,omitempty"`
}

// Swap lives in spec rather than status because the node agent writes the
// whole status object on every reconcile and would contend with it. The json
// tag on LegacyCleanup carries no omitempty so the CEL immutability rule
// always has a value to compare, independent of structural defaulting.

// LocalVolumeStatus is the observed state of one volume. The node agent
// writes it as a whole on every reconcile, about once a minute. The
// controller merge-patches only retainedAt, formerClaim, orphanedAt,
// releasedAt and, for orphans, phase.
type LocalVolumeStatus struct {
	// ObservedGeneration is the metadata.generation the node agent last
	// reconciled. When it equals metadata.generation, status describes the
	// current spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Phase is the lifecycle position. See VolumePhase for the values.
	// +optional
	Phase VolumePhase `json:"phase,omitempty"`

	// ProjectID is the XFS project ID allocated to this volume from the
	// pool's projectIDRange. Zero until allocated. This field, not the
	// filesystem, is the record of the allocation.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ProjectID uint32 `json:"projectID,omitempty"`

	// AppliedQuotaBytes is the block hard limit the kernel currently holds
	// for the project. Zero means unlimited, which is what quotaMode Account
	// and a refused enforcement both look like.
	// +optional
	AppliedQuotaBytes int64 `json:"appliedQuotaBytes,omitempty"`

	// AppliedInodeLimit is the inode hard limit the kernel currently holds.
	// Zero means unlimited. Compare usage against inodeLimit, not this.
	// +optional
	AppliedInodeLimit int64 `json:"appliedInodeLimit,omitempty"`

	// InodeLimit is the inode budget this volume is rated for, derived from
	// requestedBytes and the pool's effective inode ratio, whether or not it
	// is currently enforced. Set once the node agent has reconciled the
	// volume.
	// +optional
	InodeLimit int64 `json:"inodeLimit,omitempty"`

	// ReservationBytes is what this volume books against the pool:
	// requestedBytes * 100 / overcommitPercent.
	// +optional
	ReservationBytes int64 `json:"reservationBytes,omitempty"`

	// UsedBytes is the bytes the project currently holds, read from XFS
	// quota accounting on every reconcile. Partial while the phase is
	// Stamping.
	// +optional
	UsedBytes int64 `json:"usedBytes,omitempty"`
	// InodesUsed is the number of inodes the project currently holds.
	// Partial while the phase is Stamping.
	// +optional
	InodesUsed int64 `json:"inodesUsed,omitempty"`

	// ExceedsBlockLimit is usedBytes > requestedBytes, in every quota mode.
	// +optional
	ExceedsBlockLimit bool `json:"exceedsBlockLimit,omitempty"`
	// ExceedsInodeLimit is inodesUsed > inodeLimit, in every quota mode.
	// +optional
	ExceedsInodeLimit bool `json:"exceedsInodeLimit,omitempty"`

	// ExceedsRequest is exceedsBlockLimit or exceedsInodeLimit. The node
	// agent mirrors it into the localvolume.k8s.maxf.dev/exceeds-request
	// label so it can be selected server-side.
	// +optional
	ExceedsRequest bool `json:"exceedsRequest,omitempty"`

	// VisitedInodes counts the entries an adoption walk has stamped so far.
	// A progress indicator only; the resume position is stampCursor.
	// +optional
	VisitedInodes int64 `json:"visitedInodes,omitempty"`

	// StampCursor is where an interrupted adoption walk resumes: the last
	// entry fully handled, relative to spec.path. Empty before the walk
	// starts and after it completes.
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	StampCursor string `json:"stampCursor,omitempty"`

	// StampCompletedAt is when an adopted volume's walk finished. Unset means
	// it has not, and enforcement cannot be applied yet. Never set on native
	// volumes.
	// +optional
	StampCompletedAt *metav1.Time `json:"stampCompletedAt,omitempty"`

	// AppliedMode is the volume directory's current permission bits: "2770"
	// when the last mount applied a pod fsGroup, "0777" otherwise. Empty until
	// the volume has been provisioned once and never cleared afterwards: a
	// volume that has it and whose directory is gone has lost its data, and is
	// failed rather than recreated empty.
	// +optional
	AppliedMode string `json:"appliedMode,omitempty"`

	// RetainedAt is set while the volume's PersistentVolume is Released with
	// nothing coming to delete it. It holds the PV's lastPhaseTransitionTime
	// on clusters that record one (Kubernetes 1.29 and later) and the time
	// the controller noticed otherwise. This field, not phase, says whether a
	// volume is retained; the phase follows it one node reconcile later.
	// +optional
	RetainedAt *metav1.Time `json:"retainedAt,omitempty"`

	// FormerClaim is the claim the volume belonged to when it became
	// retained, snapshotted once and cleared together with retainedAt.
	// +optional
	FormerClaim *ClaimRef `json:"formerClaim,omitempty"`

	// OrphanedAt is set when the controller first found no Node carrying
	// this volume's identity, and cleared when one does again. The pool's
	// orphanGracePeriod is counted from it.
	// +optional
	OrphanedAt *metav1.Time `json:"orphanedAt,omitempty"`

	// ReleasedAt is set on a legacy cleanup record once the node agent has
	// removed the directory, or left it in place because it carries the project
	// ID of another LocalVolume on the node. Legacy garbage collection then
	// deletes the stranded PV and removes the finalizer.
	// +optional
	ReleasedAt *metav1.Time `json:"releasedAt,omitempty"`

	// Conditions holds one condition type, Ready. It is True with reason
	// Provisioned when the volume is serving, and True with reason
	// EnforcementRefused when it is serving but the requested limit could
	// not be applied. It is False with a reason naming the fault otherwise:
	// Pending, Stamping, StampStalled, PoolNotFound, FilesystemError,
	// ProjectIDRangeExhausted, VolumeDataMissing, ProjectIDCollision,
	// VolumePathOutsidePool, Releasing, Released or Orphaned.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Display holds human-readable copies of the figures above for
	// kubectl's columns. Read the numeric fields in scripts.
	// +optional
	Display *LocalVolumeDisplay `json:"display,omitempty"`
}

// LocalVolumeDisplay is written by the node agent alongside the usage it
// measures. Percentages are rounded down.
type LocalVolumeDisplay struct {
	// Size is spec.requestedBytes, such as "2Gi".
	// +optional
	Size string `json:"size,omitempty"`
	// Used is usedBytes and its share of requestedBytes, such as
	// "74.1Mi (3%)". Above 100% only in quotaMode Account.
	// +optional
	Used string `json:"used,omitempty"`
	// Inodes is inodesUsed and its share of inodeLimit, such as "32 (0%)".
	// +optional
	Inodes string `json:"inodes,omitempty"`
}

// The Minimum=0 marker on ProjectID is required: without it a negative status
// patch is accepted and the uint32 field then fails to decode cluster-wide.
// StampCompletedAt lives in status deliberately: the apiserver strips status
// on CREATE, so a LocalVolume restored from a backup re-walks its tree before
// anything can be enforced against it.

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=lv
// The chart renders the CRDs from templates/ so that crds.install can gate
// them and `helm upgrade` can update them. That trades away the one thing
// Helm's crds/ directory gave us for free: templated CRDs are DELETED on
// uninstall, taking every object of this kind with them. This annotation is
// what buys that back, and test/deploy asserts it over the rendered output.
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeID`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.poolName`
// +kubebuilder:printcolumn:name="Size",type=string,JSONPath=`.status.display.size`
// +kubebuilder:printcolumn:name="Used",type=string,JSONPath=`.status.display.used`
// +kubebuilder:printcolumn:name="Inodes",type=string,JSONPath=`.status.display.inodes`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.quotaMode`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Exceeds",type=boolean,JSONPath=`.status.exceedsRequest`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Requested-Bytes",type=integer,format=int64,JSONPath=`.spec.requestedBytes`,priority=1
// +kubebuilder:printcolumn:name="Used-Bytes",type=integer,format=int64,JSONPath=`.status.usedBytes`,priority=1

// LocalVolume is one directory on one node with an XFS project quota. It
// exists for as long as the data does, whether or not a
// PersistentVolumeClaim currently uses it, and it is named after the CSI
// volume handle, which is also the PersistentVolume's name. Deleting a
// LocalVolume deletes the data; an admission webhook refuses the delete while
// the PV is still in use. The one exception is a directory that carries a
// project ID other than status.projectID: it is another volume's, so it is left
// in place with a DirectoryKept event and only the LocalVolume goes.
type LocalVolume struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is the desired state, written by the controller.
	Spec LocalVolumeSpec `json:"spec"`
	// Status is the observed state, written by the node agent.
	// +optional
	Status LocalVolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// LocalVolumeList contains a list of LocalVolume.
type LocalVolumeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LocalVolume `json:"items"`
}

func init() {
	SchemeBuilder.Register(&LocalVolume{}, &LocalVolumeList{})
}
