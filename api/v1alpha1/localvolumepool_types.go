// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// QuotaMode is whether a volume's limits are enforced or only counted.
// +kubebuilder:validation:Enum=Account;Enforce
type QuotaMode string

const (
	// QuotaModeAccount stamps the project ID and reports live usage but sets
	// no limits: the volume is unbounded. Adopted volumes start here.
	QuotaModeAccount QuotaMode = "Account"

	// QuotaModeEnforce applies the block hard limit (requestedBytes) and the
	// inode hard limit (status.inodeLimit). Writes past either fail with
	// ENOSPC.
	QuotaModeEnforce QuotaMode = "Enforce"
)

// LegacyGCPolicy is what legacy garbage collection does with a Released
// local-path-provisioner PersistentVolume whose directory lies inside this
// pool and whose reclaim policy is Delete.
// +kubebuilder:validation:Enum=Retain;Delete
type LegacyGCPolicy string

const (
	// LegacyGCRetain leaves the PV and its directory alone. The PV stays
	// Released and is counted in the localvolume_legacy_uncollected metric.
	// The default.
	LegacyGCRetain LegacyGCPolicy = "Retain"

	// LegacyGCDelete removes the directory through the node agent and then
	// deletes the PV, taking over the job local-path-provisioner used to do.
	LegacyGCDelete LegacyGCPolicy = "Delete"
)

// OrphanPolicy is what the controller does with a LocalVolume whose node is
// gone: no Node carries the pool's nodeIdentityKey label with the volume's
// spec.nodeID as its value.
// +kubebuilder:validation:Enum=Retain;Delete
type OrphanPolicy string

const (
	// OrphanRetain holds orphaned volumes indefinitely. A deletion requested
	// for one waits until the node returns or an operator removes the
	// node-cleanup finalizer by hand. The default.
	OrphanRetain OrphanPolicy = "Retain"

	// OrphanDelete lets a deletion that was already requested complete: once
	// an orphaned volume has carried a deletionTimestamp for
	// orphanGracePeriod, the controller removes the node-cleanup finalizer.
	// It never deletes a PVC, a PV or a LocalVolume on its own.
	OrphanDelete OrphanPolicy = "Delete"
)

// OutOfSpacePolicy is what happens to the Node when a pool's filesystem
// reaches highWaterPercent.
// +kubebuilder:validation:Enum=Disabled;NoSchedule;NoExecute
type OutOfSpacePolicy string

const (
	// OutOfSpaceDisabled only reports events, the CapacityCritical
	// condition and metrics. No taint is applied, this is the default.
	OutOfSpaceDisabled OutOfSpacePolicy = "Disabled"

	// OutOfSpaceNoSchedule also taints the Node with
	// localvolume.k8s.maxf.dev/out-of-space:NoSchedule, so no new pod lands
	// on it. Running pods keep running.
	OutOfSpaceNoSchedule OutOfSpacePolicy = "NoSchedule"

	// OutOfSpaceNoExecute taints with effect NoExecute: pods that do not
	// tolerate the taint are deleted. Their PVCs are pinned to this node, so
	// the replacement pods stay Pending until the taint is removed. Check
	// that CNI, kube-proxy, monitoring and logging DaemonSets tolerate
	// arbitrary taints before enabling this.
	OutOfSpaceNoExecute OutOfSpacePolicy = "NoExecute"
)

// ProjectIDRange is the (inclusive) range of XFS project IDs this pool
// allocates from. Project IDs are shared per filesystem with every other
// allocator on the node, such as containerd and kubelet's ephemeral-storage
// quotas, so choose a range nothing else uses. Once set, the range can only
// be widened.
type ProjectIDRange struct {
	// Start is the first ID in the range, inclusive.
	// +kubebuilder:validation:Minimum=1
	Start uint32 `json:"start"`
	// End is the last ID in the range, inclusive. Must not be below start,
	// and the range must hold at least maxVolumesPerNode IDs when that is
	// set.
	// +kubebuilder:validation:Minimum=1
	End uint32 `json:"end"`
}

// ExhaustionPolicy configures what happens as the pool's filesystem fills.
// Fullness is measured with statfs on the filesystem, on blocks and on
// inodes - the maximum of those ratios decides. Omitting the block applies every
// field's default.
// +kubebuilder:validation:XValidation:rule="self.lowWaterPercent < self.highWaterPercent",message="lowWaterPercent must be below highWaterPercent, or the taint would apply and clear on the same reading"
type ExhaustionPolicy struct {
	// VolumeEventThresholdsPercent are the usage levels, as a percentage of
	// the volume's own limits, at which a Warning event is emitted on the
	// tenant's PersistentVolumeClaim. Empty means no per-volume events.
	// Defaults to [75, 90, 95, 100].
	// +kubebuilder:default={75,90,95,100}
	// +optional
	VolumeEventThresholdsPercent []int32 `json:"volumeEventThresholdsPercent,omitempty"`

	// PoolEventThresholdsPercent are the filesystem fullness levels at which
	// a Warning event naming the top consumers is emitted on the Node. Empty
	// means no per-pool events. Defaults to [75, 90, 95].
	// +kubebuilder:default={75,90,95}
	// +optional
	PoolEventThresholdsPercent []int32 `json:"poolEventThresholdsPercent,omitempty"`

	// OutOfSpacePolicy selects what the controller does to the Node at
	// highWaterPercent. Defaults to Disabled.
	// +kubebuilder:default=Disabled
	// +optional
	OutOfSpacePolicy OutOfSpacePolicy `json:"outOfSpacePolicy,omitempty"`

	// HighWaterPercent is the fullness at or above which the pool asks for
	// the out-of-space taint and the node reports CapacityCritical. Defaults
	// to 95.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=95
	// +optional
	HighWaterPercent int32 `json:"highWaterPercent,omitempty"`

	// LowWaterPercent is the fullness at or below which the taint may be
	// removed, once minTaintDurationSeconds has passed. Must be below
	// highWaterPercent; the gap absorbs the writes that resume the moment the
	// taint lifts, so it does not flap as easily. Defaults to 85.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=85
	// +optional
	LowWaterPercent int32 `json:"lowWaterPercent,omitempty"`

	// MinTaintDurationSeconds is the shortest time the taint stays on the
	// Node after it was applied, even if usage drops below lowWaterPercent
	// sooner. Defaults to 300.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=300
	// +optional
	MinTaintDurationSeconds int32 `json:"minTaintDurationSeconds,omitempty"`
}

// AdoptionPolicy tunes the initial adoption process for a volume, which involves tagging each file and directory with
// the project ID. Omitting the block applies the defaults.
type AdoptionPolicy struct {
	// StampInodesPerSecond caps how many entries the walk stamps per second
	// so adoption does not starve the running workload of IOPS. Zero means
	// unthrottled. Defaults to 1000, at which even a 100k-entry volume completes
	// in under two minutes.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1000
	// +optional
	StampInodesPerSecond int32 `json:"stampInodesPerSecond,omitempty"`

	// StampBudgetSeconds is how long one reconcile pass may spend walking
	// before it saves its cursor and yields to the other volumes on the
	// node. Between 1 and 30. Raise it when a volume reports StampStalled.
	// Defaults to 5. This is required because CSI volume creation has a timeout and could otherwise stall.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	// +kubebuilder:default=5
	// +optional
	StampBudgetSeconds int32 `json:"stampBudgetSeconds,omitempty"`
}

// LocalVolumePoolSpec is the configuration of one pool: a directory on an
// XFS filesystem, on a set of nodes, that volumes are created in.
//
// +kubebuilder:validation:XValidation:rule="self.path.startsWith('/')",message="path must be absolute"
// +kubebuilder:validation:XValidation:rule="!has(self.inodeLimitPerGiB) || self.inodeLimitPerGiB == 0 || self.maxInodeLimitPerGiB >= self.inodeLimitPerGiB",message="maxInodeLimitPerGiB must be at least inodeLimitPerGiB, otherwise the clamp is inoperative"
// +kubebuilder:validation:XValidation:rule="self.projectIDRange.start <= self.projectIDRange.end",message="projectIDRange.start must not exceed projectIDRange.end"
// +kubebuilder:validation:XValidation:rule="!has(self.maxVolumesPerNode) || self.maxVolumesPerNode == 0 || (self.projectIDRange.end - self.projectIDRange.start + 1) >= self.maxVolumesPerNode",message="projectIDRange must hold at least maxVolumesPerNode IDs, or a node reaches its volume cap only after project IDs have already run out"
type LocalVolumePoolSpec struct {
	// Path is the absolute path of the pool root on every selected node. It
	// must be a directory on an XFS filesystem mounted with project quota
	// accounting and enforcement, mode 0700 owned by root. When it is
	// missing, the node agent creates it if its parent directory is the
	// mount point of such a filesystem and the node has never had this root
	// before (see LocalVolumeNode status.poolRoots); otherwise create it
	// yourself. The agent never chmods an existing root. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="path is immutable"
	Path string `json:"path"`

	// NodeSelector chooses the nodes that host this pool, by label equality.
	// Empty, the default, selects every node the node agent runs on.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// NodeIdentityKey is the Node label whose value identifies a node for
	// this pool. It is the topology key on every PV, the value of
	// LocalVolume.spec.nodeID, and what decides which agent owns a volume.
	// Set a different key on clusters where hostnames do not survive node
	// recreation. Defaults to kubernetes.io/hostname. Immutable.
	// +kubebuilder:default="kubernetes.io/hostname"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodeIdentityKey is immutable"
	// +optional
	NodeIdentityKey string `json:"nodeIdentityKey,omitempty"`

	// CapacityBytes caps how much the pool may book on each node. Defaults
	// to 0, which uses the filesystem's size. Set it explicitly on every
	// pool that shares a filesystem with another pool: a pool at 0 derives
	// its limit from the whole filesystem and knows nothing of its
	// siblings' bookings, so two such pools can together book twice what
	// exists.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`

	// ReservedBytes is subtracted from the pool's allocatable capacity on
	// every node: space kept free for other users of a shared filesystem,
	// and headroom that keeps a nearly full XFS able to delete. Defaults to
	// 0.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	ReservedBytes int64 `json:"reservedBytes,omitempty"`

	// DefaultQuotaMode is the quotaMode given to volumes this driver
	// provisions. Adopted volumes always start in Account. Defaults to
	// Enforce.
	// +kubebuilder:default=Enforce
	// +optional
	DefaultQuotaMode QuotaMode `json:"defaultQuotaMode,omitempty"`

	// LegacyGCPolicy is what happens to Released local-path-provisioner PVs
	// whose directory lies inside this pool. Defaults to Retain, which
	// deletes nothing.
	// +kubebuilder:default=Retain
	// +optional
	LegacyGCPolicy LegacyGCPolicy `json:"legacyGCPolicy,omitempty"`

	// OrphanPolicy is what happens to this pool's volumes when their node is
	// gone. Defaults to Retain, which holds them until an operator decides.
	// +kubebuilder:default=Retain
	// +optional
	OrphanPolicy OrphanPolicy `json:"orphanPolicy,omitempty"`

	// OrphanGracePeriod is how long a volume must have been orphaned,
	// counted from status.orphanedAt, before orphanPolicy Delete completes an
	// already-requested deletion. A Go duration string such as 30m or 2h.
	// Defaults to 1h.
	// +kubebuilder:default="1h"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="orphanGracePeriod must be a non-negative Go duration such as 1h or 30m"
	// +optional
	OrphanGracePeriod *metav1.Duration `json:"orphanGracePeriod,omitempty"`

	// MaxOvercommitPercent caps the overcommitPercent a PVC may request
	// through the localvolume.k8s.maxf.dev/overcommit-percent annotation.
	// Defaults to 100, which makes the annotation inert; raise it to let
	// tenants overcommit up to this value.
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:default=100
	// +optional
	MaxOvercommitPercent int32 `json:"maxOvercommitPercent,omitempty"`

	// MaxVolumesPerNode caps the number of volumes on each node, advertised
	// to the scheduler through CSINode. Defaults to 0, which means no cap.
	// Read when the node agent starts; changing it needs an agent restart.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	MaxVolumesPerNode int32 `json:"maxVolumesPerNode,omitempty"`

	// InodeLimitPerGiB sets each volume's inode limit as inodes per GiB of
	// requestedBytes. Defaults to 0, which derives the ratio from the
	// filesystem on each node as min(inodesMax / sizeGiB / 2, 262144,
	// maxInodeLimitPerGiB). How full the filesystem is does not change it.
	// inodesMax and the ratio in use, effectiveInodeLimitPerGiB, are in
	// LocalVolumeNode.status.pools[].
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	// +optional
	InodeLimitPerGiB int64 `json:"inodeLimitPerGiB,omitempty"`

	// MinInodesPerVolume is the smallest inode limit any volume receives, so
	// small volumes stay usable. Defaults to 8192.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=8192
	// +optional
	MinInodesPerVolume int64 `json:"minInodesPerVolume,omitempty"`

	// MaxInodeLimitPerGiB caps inodeLimitPerGiB and the per-volume override
	// a StorageClass may set. Defaults to 262144, one inode per 4 KiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=262144
	// +optional
	MaxInodeLimitPerGiB int64 `json:"maxInodeLimitPerGiB,omitempty"`

	// InodeOversubscriptionWarnPercent is the percentage of the inodes the
	// filesystem can hold that the sum of volume inode limits may reach before
	// the node reports InodeCapacityOversubscribed. A warning only; nothing
	// is refused. Defaults to 100.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=100
	// +optional
	InodeOversubscriptionWarnPercent int32 `json:"inodeOversubscriptionWarnPercent,omitempty"`

	// ProjectIDRange is the range of XFS project IDs allocated to this pool's
	// volumes. Required. May only be widened after creation, because a
	// narrower range could exclude IDs already stamped on disk.
	// +kubebuilder:validation:XValidation:rule="self.start <= oldSelf.start && self.end >= oldSelf.end",message="projectIDRange may only widen; narrowing could exclude already-allocated IDs"
	ProjectIDRange ProjectIDRange `json:"projectIDRange"`

	// Exhaustion configures events and the out-of-space taint as the
	// filesystem fills. Omit it to take every default.
	// +kubebuilder:default={"outOfSpacePolicy": "Disabled", "highWaterPercent": 95, "lowWaterPercent": 85, "minTaintDurationSeconds": 300, "volumeEventThresholdsPercent": {75, 90, 95, 100}, "poolEventThresholdsPercent": {75, 90, 95}}
	// +optional
	Exhaustion *ExhaustionPolicy `json:"exhaustion,omitempty"`

	// Adoption tunes the stamping walk for adopted volumes. Omit it to take
	// every default.
	// +optional
	Adoption *AdoptionPolicy `json:"adoption,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=lvpool
// The chart renders the CRDs from templates/ so that crds.install can gate
// them and `helm upgrade` can update them. That trades away the one thing
// Helm's crds/ directory gave us for free: templated CRDs are DELETED on
// uninstall, taking every object of this kind with them. This annotation is
// what buys that back, and test/deploy asserts it over the rendered output.
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.spec.path`
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.spec.defaultQuotaMode`
// +kubebuilder:printcolumn:name="Out-Of-Space",type=string,JSONPath=`.spec.exhaustion.outOfSpacePolicy`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// LocalVolumePool is a directory on an XFS filesystem, on a set of nodes,
// that volumes are carved out of. A StorageClass maps to exactly one pool
// through its pool parameter. Pools are created by the administrator; the
// driver serves nothing until one exists.
type LocalVolumePool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec is the pool's configuration.
	Spec LocalVolumePoolSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// LocalVolumePoolList contains a list of LocalVolumePool.
type LocalVolumePoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LocalVolumePool `json:"items"`
}

func init() {
	SchemeBuilder.Register(&LocalVolumePool{}, &LocalVolumePoolList{})
}
