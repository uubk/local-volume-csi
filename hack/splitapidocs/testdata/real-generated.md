# API Reference

## Packages
- [localvolume.k8s.maxf.dev/v1alpha1](#localvolumek8smaxfdevv1alpha1)


## localvolume.k8s.maxf.dev/v1alpha1

Package v1alpha1 contains the API types for the local-volume CSI driver.

All three kinds are cluster-scoped: node-local storage has no meaningful
namespace, and these are administrative objects tenants must not touch.


### Resource Types
- [LocalVolume](#localvolume)
- [LocalVolumeNode](#localvolumenode)
- [LocalVolumePool](#localvolumepool)



#### AdoptionPolicy



AdoptionPolicy tunes the stamping walk that brings a pre-existing tree under
quota accounting. Pool-level rather than per-volume because the ceiling bounds
competition for the filesystem's IOPS, a property of the disk.



_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `stampInodesPerSecond` _integer_ | StampInodesPerSecond throttles the walk; zero means unthrottled. The default<br />is 1000 rather than 0 because adoption competes with the running workload for<br />IOPS, and at that rate a 100k-entry volume completes in under two minutes. | 1000 | Minimum: 0 <br />Optional: \{\} <br /> |
| `stampBudgetSeconds` _integer_ | StampBudgetSeconds bounds how long one reconcile spends walking an adopted<br />tree before it persists its cursor and requeues. The walk runs in a<br />controller pinned at MaxConcurrentReconciles: 1, so an overrunning slice<br />blocks every other volume on the node, including new provisioning.<br />Raising it is the only remedy for StampStalled, where fast-forwarding to the<br />cursor alone consumes the whole budget and no slice ever stamps anything. The<br />ceiling is 30 — half the 60s backstop csi.waitForReady gives a<br />CreateVolume caller — and zero is rejected, since a zero budget is a context<br />that has already expired. | 5 | Maximum: 30 <br />Minimum: 1 <br />Optional: \{\} <br /> |


#### ClaimRef



ClaimRef is a snapshot of the PVC a volume belonged to. Snapshotted rather
than resolved live: the PV can be deleted while the data stays, leaving this
the only record of who owned it.



_Appears in:_
- [LocalVolumeSpec](#localvolumespec)
- [LocalVolumeStatus](#localvolumestatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `namespace` _string_ |  |  | MinLength: 1 <br /> |
| `name` _string_ |  |  | MinLength: 1 <br /> |
| `uid` _string_ |  |  | Optional: \{\} <br /> |


#### ClaimSnapshot



ClaimSnapshot is a captured PersistentVolumeClaim, taken before the old
claim is deleted and replayed verbatim once the replacement PV exists.



_Appears in:_
- [SwapSpec](#swapspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `namespace` _string_ |  |  | MinLength: 1 <br /> |
| `name` _string_ |  |  | MinLength: 1 <br /> |
| `labels` _object (keys:string, values:string)_ |  |  | Optional: \{\} <br /> |
| `annotations` _object (keys:string, values:string)_ |  |  | Optional: \{\} <br /> |
| `spec` _[PersistentVolumeClaimSpec](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#persistentvolumeclaimspec-v1-core)_ | Spec is the captured claim spec. volumeName is overwritten at<br />replay time to name the replacement PV; everything else is replayed<br />as captured. |  |  |


#### ExhaustionPolicy



ExhaustionPolicy configures behaviour as the pool's filesystem fills. The
whole block is optional and a pool that omits it gets every field's default;
the pointer is what keeps the rule below off a synthesized zero-value struct.



_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `volumeEventThresholdsPercent` _integer array_ | VolumeEventThresholdsPercent are per-volume fullness levels that emit an<br />event on the owning PVC. | [75 90 95 100] | Optional: \{\} <br /> |
| `poolEventThresholdsPercent` _integer array_ | PoolEventThresholdsPercent are per-pool fullness levels that emit an<br />event on the Node. | [75 90 95] | Optional: \{\} <br /> |
| `outOfSpacePolicy` _[OutOfSpacePolicy](#outofspacepolicy)_ | OutOfSpacePolicy is Disabled by default. Enabling NoExecute evicts pods and<br />requires auditing that cluster-critical DaemonSets tolerate arbitrary taints. | Disabled | Enum: [Disabled NoSchedule NoExecute] <br />Optional: \{\} <br /> |
| `highWaterPercent` _integer_ |  | 95 | Maximum: 100 <br />Minimum: 1 <br />Optional: \{\} <br /> |
| `lowWaterPercent` _integer_ | LowWaterPercent must leave enough headroom to absorb the working set of every<br />pod that resumes writing the instant the taint lifts; a narrow gap flaps. | 85 | Maximum: 100 <br />Minimum: 1 <br />Optional: \{\} <br /> |
| `minTaintDurationSeconds` _integer_ |  | 300 | Minimum: 0 <br />Optional: \{\} <br /> |


#### LegacyGCPolicy

_Underlying type:_ _string_

LegacyGCPolicy selects what happens to a stranded legacy PersistentVolume
whose directory lies inside this pool.

_Validation:_
- Enum: [Retain Delete]

_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)

| Field | Description |
| --- | --- |
| `Retain` | LegacyGCRetain holds the PV and deletes nothing. It is the default because<br />installing a CSI driver must not begin deleting data on its own.<br /> |
| `Delete` | LegacyGCDelete removes the volume directory and then the PersistentVolume,<br />taking over the job that left with local-path-provisioner.<br /> |


#### LocalVolume



LocalVolume is one directory on one node, with a quota. It means "data we
still hold", independent of whether any PVC currently claims it.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `localvolume.k8s.maxf.dev/v1alpha1` | | |
| `kind` _string_ | `LocalVolume` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[LocalVolumeSpec](#localvolumespec)_ |  |  |  |
| `status` _[LocalVolumeStatus](#localvolumestatus)_ |  |  |  |


#### LocalVolumeNode



LocalVolumeNode is one node's capacity, written by that node's agent. It has
no spec — it is pure observation — and carries an ownerReference to the Node
so it is garbage collected when the node is removed.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `localvolume.k8s.maxf.dev/v1alpha1` | | |
| `kind` _string_ | `LocalVolumeNode` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `status` _[LocalVolumeNodeStatus](#localvolumenodestatus)_ |  |  |  |


#### LocalVolumeNodeStatus



LocalVolumeNodeStatus is per-node capacity, aggregated and per-pool. The
top-level rollup fields exist because printer columns require simple JSONPaths
and cannot render one row per element of Pools.



_Appears in:_
- [LocalVolumeNode](#localvolumenode)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ |  |  | Optional: \{\} <br /> |
| `nodeID` _string_ | NodeID is the resolved value of the pool's nodeIdentityKey. It equals<br />metadata.name under the default key and may not under a custom one: the<br />object is named for the Kubernetes Node because its ownerReference must be. |  | Optional: \{\} <br /> |
| `capacityBytes` _integer_ | CapacityBytes is Σ PoolStatus.TotalBytes, NOT Σ PoolLimitBytes — the only<br />top-level rollup whose formula is not implied by its name. |  | Optional: \{\} <br /> |
| `allocatedBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `usedBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `allocatableBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `inodesTotal` _integer_ |  |  | Optional: \{\} <br /> |
| `inodesAllocated` _integer_ |  |  | Optional: \{\} <br /> |
| `volumeCount` _integer_ |  |  | Optional: \{\} <br /> |
| `poolCount` _integer_ |  |  | Optional: \{\} <br /> |
| `pools` _[PoolStatus](#poolstatus) array_ |  |  | Optional: \{\} <br /> |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#condition-v1-meta) array_ | Conditions carries three types: Ready, with a reason naming the specific<br />fault; InodeCapacityOversubscribed, warning that the sum of inode limits<br />exceeds the filesystem's estimate; and CapacityCritical, true while any pool<br />is at or above its highWaterPercent on blocks or inodes.<br />There is deliberately no QuotaSupported condition: it would read True on<br />every healthy node forever. |  | Optional: \{\} <br /> |


#### LocalVolumePool



LocalVolumePool is admin configuration for one pool of node-local storage.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `localvolume.k8s.maxf.dev/v1alpha1` | | |
| `kind` _string_ | `LocalVolumePool` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[LocalVolumePoolSpec](#localvolumepoolspec)_ |  |  |  |


#### LocalVolumePoolSpec



LocalVolumePoolSpec is admin configuration for one pool of node-local storage.



_Appears in:_
- [LocalVolumePool](#localvolumepool)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `path` _string_ | Path is the pool root. It need not be a mount point, and it is immutable<br />because existing volumes resolved their own paths against it. |  |  |
| `nodeSelector` _object (keys:string, values:string)_ | NodeSelector chooses which nodes host this pool. Empty selects all. |  | Optional: \{\} <br /> |
| `nodeIdentityKey` _string_ | NodeIdentityKey is the node label whose VALUE defines node identity, used for<br />PV affinity, LocalVolume.spec.nodeID and which CRs an agent claims. It lives<br />here rather than on the StorageClass so those three cannot disagree, and it<br />is immutable because changing it re-keys every existing volume at once. | kubernetes.io/hostname | Optional: \{\} <br /> |
| `capacityBytes` _integer_ | CapacityBytes caps the pool. Zero derives it from the filesystem. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `reservedBytes` _integer_ | ReservedBytes is held back for other tenants of a shared filesystem. It also<br />keeps a full pool recoverable, since a genuinely full XFS can struggle with<br />the metadata operations cleanup requires. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `defaultQuotaMode` _[QuotaMode](#quotamode)_ | DefaultQuotaMode applies to natively provisioned volumes. Adopted volumes<br />default to Account regardless, since they may already exceed their size. | Enforce | Enum: [Account Enforce] <br />Optional: \{\} <br /> |
| `legacyGCPolicy` _[LegacyGCPolicy](#legacygcpolicy)_ | LegacyGCPolicy governs legacy garbage collection for PersistentVolumes<br />provisioned by rancher.io/local-path whose directory lies inside THIS pool.<br />Scoped per pool because containment already is, and not per PV because the<br />trigger is a tenant deleting their PVC, too late for anyone to annotate it. | Retain | Enum: [Retain Delete] <br />Optional: \{\} <br /> |
| `orphanPolicy` _[OrphanPolicy](#orphanpolicy)_ | OrphanPolicy is what the orphan reaper does with this pool's volumes whose<br />node no longer exists: Retain, the default, holds them, while Delete unblocks<br />already-requested deletions once OrphanGracePeriod has elapsed. See the<br />OrphanPolicy constants for exactly what Delete does and does not do. | Retain | Enum: [Retain Delete] <br />Optional: \{\} <br /> |
| `orphanGracePeriod` _[Duration](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#duration-v1-meta)_ | OrphanGracePeriod is how long a volume must have been orphaned — counted<br />from status.orphanedAt, not from a policy change — before OrphanPolicy Delete<br />releases a requested deletion. It bounds how long a node may be absent before<br />its in-flight deletions are given up on; the default hour covers a node<br />replaced by automation whose disk returns with the same identity.<br />A pointer so a typed create can omit it: a value-typed Duration marshals as<br />"0s" even under omitempty. The CEL rule's real job is refusing an unparseable<br />string, which would otherwise break every typed client's decode. | 1h | Optional: \{\} <br /> |
| `maxOvercommitPercent` _integer_ | MaxOvercommitPercent clamps per-claim overcommit requests. The default of 100<br />makes the PVC annotation inert until an admin opts in, since an unclamped<br />annotation is a cross-tenant denial of service. | 100 | Minimum: 100 <br />Optional: \{\} <br /> |
| `maxVolumesPerNode` _integer_ | MaxVolumesPerNode is advertised via NodeGetInfo. Zero means unbounded. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `inodeLimitPerGiB` _integer_ | InodeLimitPerGiB derives each volume's mandatory inode limit. Zero, the<br />default, means derive from the filesystem: the node computes<br />min(f_files / sizeGiB / 2, 262144, maxInodeLimitPerGiB) at pool resolution.<br />A static default cannot express this, because mkfs.xfs steps imaxpct from 25%<br />to 5% at 1 TiB — so a 1.5 TiB filesystem has fewer inodes than a 512 GiB one,<br />and a pool spans nodes whose filesystems differ. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `minInodesPerVolume` _integer_ | MinInodesPerVolume floors small volumes so a 100 MiB config volume is<br />not capped purely as an artifact of the ratio. | 8192 | Minimum: 1 <br />Optional: \{\} <br /> |
| `maxInodeLimitPerGiB` _integer_ | MaxInodeLimitPerGiB clamps StorageClass overrides. | 262144 | Minimum: 1 <br />Optional: \{\} <br /> |
| `inodeOversubscriptionWarnPercent` _integer_ | InodeOversubscriptionWarnPercent is the threshold at which the sum of inode<br />limits crossing the filesystem estimate raises a warning. Warning only. | 100 | Minimum: 1 <br />Optional: \{\} <br /> |
| `projectIDRange` _[ProjectIDRange](#projectidrange)_ | ProjectIDRange may only ever widen: a narrowed range could exclude IDs<br />already stamped on disk. |  |  |
| `exhaustion` _[ExhaustionPolicy](#exhaustionpolicy)_ | Exhaustion configures behaviour as the pool's filesystem fills. A pool that<br />omits it entirely gets every field's default, via the literal marker below.<br />The default is spelled out field-by-field rather than as a bare \{\} because the<br />apiserver validates a declared default against the field's own CEL rules<br />literally, without first materializing each property's default — a bare \{\}<br />fails CRD establishment on the water-mark rule. Keep it byte-for-byte in sync<br />with the per-field markers above, which is what a client sees when exhaustion<br />is sent as an explicit \{\} (TestPoolExplicitEmptyExhaustionMatchesOmitted).<br />A pointer so "genuinely absent" is representable: encoding/json never omits a<br />struct-typed field, so a zero value would make the CEL rule evaluate 0 < 0. | \{ highWaterPercent:95 lowWaterPercent:85 minTaintDurationSeconds:300 outOfSpacePolicy:Disabled poolEventThresholdsPercent:[75 90 95] volumeEventThresholdsPercent:[75 90 95 100] \} | Optional: \{\} <br /> |
| `adoption` _[AdoptionPolicy](#adoptionpolicy)_ | Adoption tunes the stamping walk that brings a pre-existing tree under quota<br />accounting. Unlike Exhaustion above it carries no default marker, so an<br />omitted block reaches consuming code as a genuine nil rather than a<br />synthesized struct — the apiserver will not materialize an absent optional<br />struct just to apply its fields' defaults.<br />Callers must read a nil Adoption as "apply both defaults", never as<br />"unthrottled" or "no budget": the first would walk a live workload at full<br />speed, the second would stall every adopted volume on the pool forever. |  | Optional: \{\} <br /> |


#### LocalVolumeSpec



LocalVolumeSpec is the desired state of one volume.



_Appears in:_
- [LocalVolume](#localvolume)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `nodeID` _string_ | NodeID is the VALUE of the pool's nodeIdentityKey, not necessarily the<br />Kubernetes node name. |  | MinLength: 1 <br /> |
| `poolName` _string_ |  |  | MinLength: 1 <br /> |
| `path` _string_ |  |  |  |
| `requestedBytes` _integer_ | RequestedBytes is mutable: expansion works by changing it. |  | Minimum: 1 <br /> |
| `overcommitPercent` _integer_ | OvercommitPercent divides the pool RESERVATION only; bhard is always the<br />full requested size. Values below 100 would under-provision. | 100 | Minimum: 100 <br />Optional: \{\} <br /> |
| `quotaMode` _[QuotaMode](#quotamode)_ |  | Enforce | Enum: [Account Enforce] <br />Optional: \{\} <br /> |
| `provenance` _[Provenance](#provenance)_ | Provenance records where this volume came from, written once at creation<br />and never again. Immutable so an operator cannot launder an adopted volume<br />into Native and then into Enforce, risking ENOSPC on live migrated data. | Native | Enum: [Native Adopted] <br />Optional: \{\} <br /> |
| `legacyCleanup` _boolean_ | LegacyCleanup marks this object as a legacy-GC cleanup record rather than a<br />volume to serve: the node agent never provisions a marked record, it only<br />carries the node-cleanup finalizer so deletion runs the release path.<br />Immutable, since flipping it either strands a live volume or provisions a<br />legacy tree that was meant to be erased. | false | Optional: \{\} <br /> |
| `claim` _[ClaimRef](#claimref)_ | Claim is the PVC this volume backs, snapshotted at CreateVolume because the<br />node agent has no cluster-wide read on PersistentVolumes to derive it from.<br />Deliberately mutable: a Retained volume rebound to a new PVC changes hands. |  | Optional: \{\} <br /> |
| `inodeLimitPerGiB` _integer_ | InodeLimitPerGiB overrides the pool's ratio for this one volume, clamped by<br />the pool's maxInodeLimitPerGiB. Zero means "use the pool's own resolution";<br />there is no static default because mkfs.xfs steps imaxpct at 1 TiB. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `swap` _[SwapSpec](#swapspec)_ | Swap is the Tier 3 intent, written by the controller when it observes the<br />swap annotation on the backing PV. In spec rather than status because the<br />node agent writes the whole status object and would contend with it. |  | Optional: \{\} <br /> |


#### LocalVolumeStatus



LocalVolumeStatus is the observed state of one volume.



_Appears in:_
- [LocalVolume](#localvolume)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ |  |  | Optional: \{\} <br /> |
| `phase` _[VolumePhase](#volumephase)_ |  |  | Enum: [Pending Stamping Ready Failed Releasing Orphaned Retained] <br />Optional: \{\} <br /> |
| `projectID` _integer_ | ProjectID is the source of truth for the allocation; it lives in etcd so it<br />survives agent restarts. Minimum=0 is required: without it a negative status<br />patch is accepted and the uint32 field then fails to decode, cluster-wide. |  | Minimum: 0 <br />Optional: \{\} <br /> |
| `appliedQuotaBytes` _integer_ | AppliedQuotaBytes is the actual bhard. Zero means unlimited. |  | Optional: \{\} <br /> |
| `appliedInodeLimit` _integer_ | AppliedInodeLimit is the actual d_ino_hardlimit the kernel holds; zero means<br />unlimited, which is what Account mode looks like. This is NOT the number to<br />compare usage against — see InodeLimit. |  | Optional: \{\} <br /> |
| `inodeLimit` _integer_ | InodeLimit is the derived rating: the inode limit this volume is held to<br />whether or not it is currently enforced, the inode analogue of<br />spec.requestedBytes. It lives in status because the limit is derived per<br />node from the filesystem's f_files, so there is no spec-side request. |  | Optional: \{\} <br /> |
| `reservationBytes` _integer_ | ReservationBytes is requestedBytes * 100 / overcommitPercent, and is what<br />counts against the pool budget — NOT requestedBytes. |  | Optional: \{\} <br /> |
| `usedBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `inodesUsed` _integer_ |  |  | Optional: \{\} <br /> |
| `exceedsBlockLimit` _boolean_ | ExceedsBlockLimit is usedBytes > requestedBytes — not appliedQuotaBytes,<br />which is 0 in Account mode. |  | Optional: \{\} <br /> |
| `exceedsInodeLimit` _boolean_ | ExceedsInodeLimit is inodesUsed > inodeLimit, the rating rather than<br />appliedInodeLimit, which is zero in Account mode. |  | Optional: \{\} <br /> |
| `exceedsRequest` _boolean_ | ExceedsRequest is either of the above. It drives a selector label rather<br />than a field selector, because selectable fields need Kubernetes 1.30+. |  | Optional: \{\} <br /> |
| `visitedInodes` _integer_ | VisitedInodes is how many entries this volume's adoption walk has stamped so<br />far, accumulated across the resumed slices of one walk and reset when a<br />fresh walk starts. It is a progress indicator, not the resume cursor. |  | Optional: \{\} <br /> |
| `stampCursor` _string_ | StampCursor is the resume position of an adoption walk: the last entry fully<br />handled, relative to spec.path. A path rather than an index because the tree<br />mutates during the walk; cleared on completion since it holds a filename<br />from the tenant's own data. |  | MaxLength: 4096 <br />Optional: \{\} <br /> |
| `stampCompletedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | StampCompletedAt is when this volume's adoption walk finished; nil means it<br />has not. Being in status is load-bearing: the apiserver strips status on<br />CREATE, so a restored backup re-walks before anything is enforced. |  | Optional: \{\} <br /> |
| `appliedMode` _string_ | AppliedMode is the directory mode actually set: "2770" under fsGroup<br />delegation, "0777" otherwise. |  | Optional: \{\} <br /> |
| `retainedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | RetainedAt is when this volume's PersistentVolume went to Released with<br />nothing coming to delete it, taken from the PV's lastPhaseTransitionTime<br />where the apiserver records one and the observation time otherwise. The<br />phase follows this field rather than the reverse, so ask this field rather<br />than status.phase whether a volume is retained. |  | Optional: \{\} <br /> |
| `formerClaim` _[ClaimRef](#claimref)_ | FormerClaim is the PVC this volume belonged to when its PV went Released<br />under Retain, snapshotted once when RetainedAt is set and cleared with it.<br />Absent only when the PV's claimRef and spec.claim were both unusable, which<br />no kube-controller-manager path produces but a hand-edited PV can. |  | Optional: \{\} <br /> |
| `orphanedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | OrphanedAt is when the orphan reaper first found no Node carrying this<br />volume's identity, cleared on the first pass that finds one again. This is<br />the one status field whose phase the controller writes, since the node is<br />absent by definition; set once so a restart cannot extend the grace period. |  | Optional: \{\} <br /> |
| `releasedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | ReleasedAt is a cleanup record's completion signal: the directory and<br />descriptor are gone and the project's kernel limits are cleared. Legacy GC<br />finishes on it, because inferring completion from the record's absence<br />mistook a hand-cleared finalizer for a deleted directory. |  | Optional: \{\} <br /> |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#condition-v1-meta) array_ |  |  | Optional: \{\} <br /> |


#### OrphanPolicy

_Underlying type:_ _string_

OrphanPolicy selects what the controller's orphan reaper does with a
LocalVolume whose node object no longer exists: no Node currently carries the
pool's nodeIdentityKey with the volume's spec.nodeID as its value.

_Validation:_
- Enum: [Retain Delete]

_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)

| Field | Description |
| --- | --- |
| `Retain` | OrphanRetain holds every orphaned volume indefinitely, the default, because<br />a stuck PVC is a better failure than data vanishing silently. Releasing one<br />means an admin clearing the node-cleanup finalizer by hand.<br /> |
| `Delete` | OrphanDelete unblocks a deletion that was ALREADY REQUESTED: once an<br />orphaned record has carried a deletionTimestamp for orphanGracePeriod, the<br />reaper removes the finalizer no node will ever clear. It never deletes a<br />PVC, a PersistentVolume or a LocalVolume itself.<br /> |


#### OutOfSpacePolicy

_Underlying type:_ _string_

OutOfSpacePolicy selects what happens when a pool's filesystem fills.

_Validation:_
- Enum: [Disabled NoSchedule NoExecute]

_Appears in:_
- [ExhaustionPolicy](#exhaustionpolicy)

| Field | Description |
| --- | --- |
| `Disabled` | OutOfSpaceDisabled emits events, conditions and metrics only.<br /> |
| `NoSchedule` | OutOfSpaceNoSchedule taints the node to stop new pods landing on it.<br /> |
| `NoExecute` | OutOfSpaceNoExecute taints the node and evicts non-tolerating pods.<br />Evicted pods will NOT reschedule: their PVCs are node-affine, so they go<br />Pending until the taint clears. That is intended, but it makes this<br />"stopped pending human intervention" rather than a drain.<br /> |


#### PoolStatus



PoolStatus is one pool's observed capacity on one node.



_Appears in:_
- [LocalVolumeNodeStatus](#localvolumenodestatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |
| `path` _string_ |  |  |  |
| `filesystemID` _string_ | FilesystemID is st_dev. Pools sharing a filesystem must be deduplicated by<br />it before capacity is reported, or the same free space is counted twice. |  | Optional: \{\} <br /> |
| `totalBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `filesystemAvailBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `poolLimitBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `reservedBytes` _integer_ |  |  | Optional: \{\} <br /> |
| `allocatedBytes` _integer_ | AllocatedBytes is the sum of reservations — what is booked. Each is<br />recomputed from the volume's spec rather than read from its status, and no<br />phase filters the sum. |  | Optional: \{\} <br /> |
| `allocatableBytes` _integer_ | AllocatableBytes is min(fsAvail, poolLimit - reserved - allocated). |  | Optional: \{\} <br /> |
| `usedBytes` _integer_ | UsedBytes is the sum of actual on-disk consumption. It diverges from<br />AllocatedBytes under overcommit by design, and the gap is the signal for<br />whether that overcommit is justified. |  | Optional: \{\} <br /> |
| `inodesTotal` _integer_ | InodesTotal is statfs f_files, the kernel's own estimate. It is pinned flat<br />across the normal operating range and falls only near-full; it never grows. |  | Optional: \{\} <br /> |
| `inodesFree` _integer_ |  |  | Optional: \{\} <br /> |
| `inodesAllocated` _integer_ | InodesAllocated is the sum of the per-volume inode RATINGS<br />(LocalVolume.status.inodeLimit), not of the applied limits, which are 0 in<br />Account mode. It MAY exceed InodesTotal — that is oversubscription, which we<br />report but never enforce.<br />Unlike AllocatedBytes this is an observation, not a derivation from spec, so<br />a Pending or Stamping volume contributes 0 and the figure lags by up to one<br />60s pool resync after each provision. |  | Optional: \{\} <br /> |
| `effectiveInodeLimitPerGiB` _integer_ | EffectiveInodeLimitPerGiB is the ratio this node actually applies, derived<br />from f_files when the pool leaves inodeLimitPerGiB at zero and clamped by<br />maxInodeLimitPerGiB either way. Published rather than inferred from the pool<br />spec because it varies per node, as filesystems do. |  | Optional: \{\} <br /> |
| `volumeCount` _integer_ |  |  | Optional: \{\} <br /> |


#### ProjectIDRange



ProjectIDRange bounds the XFS project IDs this pool may allocate; the range
is configurable because project IDs are a global namespace per filesystem and
containerd and kubelet allocate from it too.



_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `start` _integer_ |  |  | Minimum: 1 <br /> |
| `end` _integer_ |  |  | Minimum: 1 <br /> |


#### Provenance

_Underlying type:_ _string_

Provenance records where a volume came from. It selects the default quota
mode: native volumes start empty, adopted ones may already exceed their size.

_Validation:_
- Enum: [Native Adopted]

_Appears in:_
- [LocalVolumeSpec](#localvolumespec)

| Field | Description |
| --- | --- |
| `Native` |  |
| `Adopted` |  |


#### QuotaMode

_Underlying type:_ _string_

QuotaMode selects whether a volume's limits are enforced or merely accounted.
There is deliberately no read-only mode: project accounting is independent of
enforcement, so Account already reports live usage with no enforcement risk.

_Validation:_
- Enum: [Account Enforce]

_Appears in:_
- [LocalVolumePoolSpec](#localvolumepoolspec)
- [LocalVolumeSpec](#localvolumespec)

| Field | Description |
| --- | --- |
| `Account` | QuotaModeAccount stamps a project ID but leaves both limits at zero, so<br />usage is reported and the volume stays unbounded.<br /> |
| `Enforce` | QuotaModeEnforce applies both the block and inode hard limits.<br /> |


#### SwapSpec



SwapSpec is the recorded intent for a Tier 3 swap, plus the snapshot that
makes it recoverable after the controller dies mid-sequence. It carries no
step counter: the reconciler infers its position from observed state.



_Appears in:_
- [LocalVolumeSpec](#localvolumespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `requestedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | RequestedAt is when the controller captured the intent. |  |  |
| `formerPVUID` _string_ | FormerPVUID is the UID of the legacy PersistentVolume this swap replaces.<br />It is the delete precondition: deleting by name alone would delete whatever<br />object currently holds that name. |  | Optional: \{\} <br /> |
| `reclaimPolicy` _string_ | ReclaimPolicy is what the replacement PV must carry, resolved from the<br />captured claim's StorageClass. Captured rather than resolved at replay time<br />so an admin editing the class mid-sequence cannot change the swap. |  | Optional: \{\} <br /> |
| `claim` _[ClaimSnapshot](#claimsnapshot)_ | Claim is the captured PersistentVolumeClaim. Cleared on completion. |  | Optional: \{\} <br /> |
| `completedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.27/#time-v1-meta)_ | CompletedAt is set when the swap has finished. Its presence makes this<br />record inert and releases the retained-volume delete guard. |  | Optional: \{\} <br /> |


#### VolumePhase

_Underlying type:_ _string_

VolumePhase is the lifecycle position of a volume.

_Validation:_
- Enum: [Pending Stamping Ready Failed Releasing Orphaned Retained]

_Appears in:_
- [LocalVolumeStatus](#localvolumestatus)

| Field | Description |
| --- | --- |
| `Pending` |  |
| `Stamping` |  |
| `Ready` |  |
| `Failed` |  |
| `Releasing` | VolumePhaseReleasing means the node agent is removing the directory<br />and releasing the project ID.<br /> |
| `Orphaned` | VolumePhaseOrphaned means the owning node no longer exists. Held rather<br />than deleted so a stuck PVC is visible instead of data vanishing silently.<br /> |
| `Retained` | VolumePhaseRetained means the PVC was deleted under reclaimPolicy Retain.<br />Not terminal: a rebound PV returns the volume to Ready.<br /> |


