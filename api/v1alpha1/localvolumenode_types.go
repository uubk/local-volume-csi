// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// PoolStatus is one pool's observed capacity on one node as derived from statfs on the
// pool's filesystem and from the LocalVolumes assigned to it. The
// filesystem-derived fields read zero when the pool cannot be inspected on
// this node; the volume-derived ones (allocatedBytes, usedBytes,
// volumeCount) do not.
type PoolStatus struct {
	// Name of the LocalVolumePool.
	Name string `json:"name"`
	// Path of the pool root on this node.
	Path string `json:"path"`

	// FilesystemID identifies the filesystem the pool root is on (st_dev).
	// Pools sharing an ID share their free space and are counted once in the
	// node-level rollup.
	// +optional
	FilesystemID string `json:"filesystemID,omitempty"`

	// TotalBytes is the size of the filesystem.
	// +optional
	TotalBytes int64 `json:"totalBytes,omitempty"`
	// FilesystemAvailBytes is the free space on the filesystem right now.
	// +optional
	FilesystemAvailBytes int64 `json:"filesystemAvailBytes,omitempty"`
	// PoolLimitBytes is the pool's capacity cap on this node: the pool's
	// capacityBytes, or the filesystem size when that is zero.
	// +optional
	PoolLimitBytes int64 `json:"poolLimitBytes,omitempty"`
	// ReservedBytes is the pool's reservedBytes.
	// +optional
	ReservedBytes int64 `json:"reservedBytes,omitempty"`

	// AllocatedBytes is the sum of every assigned volume's reservation
	// (requestedBytes * 100 / overcommitPercent), in every phase.
	// +optional
	AllocatedBytes int64 `json:"allocatedBytes,omitempty"`
	// AllocatableBytes is what a new volume may still request on this node:
	// min(filesystemAvailBytes, poolLimitBytes - reservedBytes -
	// allocatedBytes).
	// +optional
	AllocatableBytes int64 `json:"allocatableBytes,omitempty"`
	// UsedBytes is the sum of the assigned volumes' usedBytes. Under
	// overcommit it is smaller than allocatedBytes; the gap shows how much of
	// the overcommit is in use.
	// +optional
	UsedBytes int64 `json:"usedBytes,omitempty"`

	// InodesTotal is the filesystem's inode capacity estimate (statfs
	// f_files, what df -i reports). It counts only inodes that still fit into
	// free space, so it falls as the filesystem fills up: below 1 TiB, from
	// about 75 percent full.
	// +optional
	InodesTotal int64 `json:"inodesTotal,omitempty"`
	// InodesFree is the filesystem's free inode count (statfs f_ffree).
	// +optional
	InodesFree int64 `json:"inodesFree,omitempty"`
	// InodesMax is how many inodes the filesystem can hold, from its size and
	// imaxpct. It changes only when the filesystem is grown or imaxpct is
	// changed. The default inode ratio is derived from it.
	// +optional
	InodesMax int64 `json:"inodesMax,omitempty"`
	// InodesAllocated is the sum of the assigned volumes' inodeLimit ratings,
	// including volumes in Account mode. It may exceed inodesMax; that is
	// reported as InodeCapacityOversubscribed and never enforced. A newly
	// provisioned volume is counted after the next resync.
	// +optional
	InodesAllocated int64 `json:"inodesAllocated,omitempty"`

	// EffectiveInodeLimitPerGiB is the inodes-per-GiB ratio this node applies
	// to volumes in this pool: the pool's inodeLimitPerGiB, or the value
	// derived from the filesystem when that is zero.
	// +optional
	EffectiveInodeLimitPerGiB int64 `json:"effectiveInodeLimitPerGiB,omitempty"`

	// VolumeCount is the number of LocalVolumes assigned to this pool on this
	// node.
	// +optional
	VolumeCount int32 `json:"volumeCount,omitempty"`
}

// PoolRootRecord notes that a pool root existed and was usable on this node.
type PoolRootRecord struct {
	// Path is the pool root's path on the host.
	Path string `json:"path"`
	// FirstSeenAt is when the agent first found this root usable.
	FirstSeenAt metav1.Time `json:"firstSeenAt"`
}

// LocalVolumeNodeStatus is one node's observed capacity, written by that
// node's agent about once a minute. The top-level fields roll the pools up,
// counting pools on the same filesystem once, so kubectl get can print them;
// the pool element carries the per-pool breakdown.
type LocalVolumeNodeStatus struct {
	// ObservedAt is when the agent last wrote this status. The controller
	// treats a status older than three minutes as a node that is not
	// reporting and places no new volumes on it.
	// +optional
	ObservedAt metav1.Time `json:"observedAt,omitempty"`

	// NodeID is this node's identity: the value of the pools' nodeIdentityKey
	// label. Equal to metadata.name under the default key.
	// +optional
	NodeID string `json:"nodeID,omitempty"`

	// CapacityBytes is the total size of the filesystems behind this node's
	// pools.
	// +optional
	CapacityBytes int64 `json:"capacityBytes,omitempty"`
	// AllocatedBytes is the sum of every volume's reservation on this node.
	// +optional
	AllocatedBytes int64 `json:"allocatedBytes,omitempty"`
	// UsedBytes is the sum of every volume's usedBytes on this node.
	// +optional
	UsedBytes int64 `json:"usedBytes,omitempty"`
	// AllocatableBytes is what new volumes may still book on this node, over
	// all pools.
	// +optional
	AllocatableBytes int64 `json:"allocatableBytes,omitempty"`
	// InodesTotal is the inode capacity of the filesystems behind this
	// node's pools.
	// +optional
	InodesTotal int64 `json:"inodesTotal,omitempty"`
	// InodesAllocated is the sum of every volume's inode rating on this
	// node.
	// +optional
	InodesAllocated int64 `json:"inodesAllocated,omitempty"`
	// VolumeCount is the number of LocalVolumes on this node.
	// +optional
	VolumeCount int32 `json:"volumeCount,omitempty"`
	// PoolCount is the number of pools that select this node, usable or not.
	// +optional
	PoolCount int32 `json:"poolCount,omitempty"`

	// Pools is the per-pool breakdown, one entry per pool that selects this
	// node.
	// +optional
	// +listType=map
	// +listMapKey=name
	Pools []PoolStatus `json:"pools,omitempty"`

	// PoolRoots lists every pool root path this node has had in a usable
	// state. The agent creates a missing pool root only when its path is not
	// listed here, so a root that existed and then disappeared, because the
	// wrong disk is mounted or the directory was removed, is reported as
	// PoolRootLost instead of being recreated empty. Entries are never
	// removed by the agent; deleting this LocalVolumeNode clears them.
	// +optional
	// +listType=map
	// +listMapKey=path
	PoolRoots []PoolRootRecord `json:"poolRoots,omitempty"`

	// Conditions carries three types. Ready is False when the node cannot
	// serve volumes, with a reason naming the fault and the remedy in
	// its message. InodeCapacityOversubscribed is True when the sum of inode
	// limits exceeds what the filesystem can hold. CapacityCritical is True
	// while any pool is at or above its highWaterPercent on blocks or inodes.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Display holds human-readable copies of the totals above for
	// kubectl's columns. Read the numeric fields in scripts.
	// +optional
	Display *LocalVolumeNodeDisplay `json:"display,omitempty"`
}

// LocalVolumeNodeDisplay is written by the node agent with the totals.
// Percentages are shares of capacityBytes, rounded down.
type LocalVolumeNodeDisplay struct {
	// Capacity is capacityBytes, such as "400Gi".
	// +optional
	Capacity string `json:"capacity,omitempty"`
	// Allocated is allocatedBytes and its share of capacity.
	// +optional
	Allocated string `json:"allocated,omitempty"`
	// Used is usedBytes and its share of capacity.
	// +optional
	Used string `json:"used,omitempty"`
	// Available is allocatableBytes.
	// +optional
	Available string `json:"available,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=lvnode
// The chart renders the CRDs from templates/ so that crds.install can gate
// them and `helm upgrade` can update them. That trades away the one thing
// Helm's crds/ directory gave us for free: templated CRDs are DELETED on
// uninstall, taking every object of this kind with them. This annotation is
// what buys that back, and test/deploy asserts it over the rendered output.
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Capacity",type=string,JSONPath=`.status.display.capacity`
// +kubebuilder:printcolumn:name="Allocated",type=string,JSONPath=`.status.display.allocated`
// +kubebuilder:printcolumn:name="Used",type=string,JSONPath=`.status.display.used`
// +kubebuilder:printcolumn:name="Available",type=string,JSONPath=`.status.display.available`
// +kubebuilder:printcolumn:name="Volumes",type=integer,JSONPath=`.status.volumeCount`
// +kubebuilder:printcolumn:name="Pools",type=integer,JSONPath=`.status.poolCount`
// +kubebuilder:printcolumn:name="Inodes",type=integer,format=int64,JSONPath=`.status.inodesAllocated`,priority=1

// LocalVolumeNode is one node's capacity and health as seen by that node's
// agent. It has no spec. It is named after the Node, owned by it, and
// garbage-collected with it.
type LocalVolumeNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Status is written by the node agent.
	// +optional
	Status LocalVolumeNodeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// LocalVolumeNodeList contains a list of LocalVolumeNode.
type LocalVolumeNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LocalVolumeNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&LocalVolumeNode{}, &LocalVolumeNodeList{})
}
