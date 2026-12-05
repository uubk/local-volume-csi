---
title: Objects and state
weight: 3
---

## Objects and state

The field-by-field reference is in the [API reference](/docs/api/). This page is
about the relationships: names, who writes what, the state machine and the
signals each object carries.

### Naming

- A `LocalVolume` has the same name as its `PersistentVolume` and the CSI
  volume handle (`pvc-<uid>`). Adopted volumes are named after the legacy PV
  they adopt. The delete guard looks the PV up by that name.
- A `LocalVolumeNode` has the same name as its `Node` and is owned by it, so
  it disappears with the Node.
- `LocalVolume.spec.nodeID` is not necessarily the Node name: it is the value
  of the pool's `nodeIdentityKey` label. Even with the default key,
  `kubernetes.io/hostname`, check the label value rather than assuming it
  equals the Node name.

### Who writes what

| Object, field | Writer |
|---|---|
| `LocalVolumePool` | administrator |
| `LocalVolume.spec` | controller: `CreateVolume`, adoption (`nodeID`, `poolName`, `path`, `requestedBytes`, `quotaMode`, `provenance`, `claim`); `ControllerExpandVolume` and GrowToActual (`requestedBytes`); the swap reconciler (`swap`); the retained reconciler (`claim` on rebind). Operators patch `quotaMode`. |
| `LocalVolume.status` | Node agent: provisioning, usage and teardown, including `releasedAt` after legacy cleanup. Controller: retention and orphan marks, the orphan phase and `Ready` condition, and `releasedAt` for an orphaned cleanup record released after grace. |
| `LocalVolume` labels | node agent: `exceeds-request`. Operators: `enforcement`. |
| `LocalVolume` finalizer `node-cleanup` | For ordinary volumes, the agent adds it before provisioning and removes it after teardown; the reaper can release an orphan deletion under `orphanPolicy: Delete`. For legacy cleanup records, legacy GC manages the finalizer and waits for `releasedAt`. |
| `LocalVolumeNode.status` | node agent |
| `Node` taints and annotations | controller (exhaustion reconciler) |
| `PersistentVolume` | external-provisioner; the swap reconciler and legacy GC during migration |
| `PersistentVolumeClaim` | tenant; GrowToActual (size); the swap reconciler (delete and recreate) |
| Events | controller on PVCs, Nodes, PVs, `LocalVolume`s and `LocalVolumeNode`s; node agent on `LocalVolume`s |

### LocalVolume phases

```mermaid
stateDiagram-v2
  [*] --> Pending: created by the controller
  Pending --> Ready: native volume provisioned
  Pending --> Stamping: adopted volume, walk started
  Stamping --> Ready: walk complete
  Ready --> Retained: PV Released, nothing will delete it
  Retained --> Ready: PV rebound
  Ready --> Failed: directory gone, project ID collision
  Pending --> Failed: path outside the pool
  Ready --> Orphaned: no Node carries the identity
  Orphaned --> Ready: node returned, agent re-derived
  Ready --> Releasing: deletion requested
  Releasing --> [*]: finalizer removed
```

- `Pending` is also where every recoverable fault parks a volume; the
  `Ready` condition reason states the fault and the agent retries.
- Any phase can become `Orphaned`, and a returning node re-derives the phase
  from the filesystem. A volume that was provisioned before and has no
  directory when the node returns becomes `Failed` with `VolumeDataMissing`.
- `Failed` is terminal. The agent does not retry it; deleting the
  `LocalVolume` is the only way out. After `ProjectIDCollision`, that leaves
  the directory in place.
- `retainedAt` and `orphanedAt` are authoritative. The agent derives the
  retained phase on its next reconcile. The controller sets `Orphaned`
  itself, without waiting for an absent agent; when the node returns, the
  agent rechecks the filesystem before reporting a usable phase.

### LocalVolume `Ready` condition

| Reason | Status | Phase | Meaning |
|---|---|---|---|
| `Provisioned` | True | Ready | Directory, project ID and limits all match the spec. |
| `EnforcementRefused` | True | Ready | Serving, but `Enforce` was asked for and the node declined: usage exceeds the limit or the walk is unfinished. `appliedQuotaBytes` reads 0. |
| `Pending` | False | Pending | Not reconciled yet. |
| `Stamping` | False | Stamping | Adoption walk in progress; usage is partial. |
| `StampStalled` | False | Stamping | A walk slice made no progress; raise the pool's `stampBudgetSeconds`. |
| `PoolNotFound` | False | Pending | `spec.poolName` names no pool that selects this node. |
| `FilesystemError` | False | Pending | A filesystem or quota call failed; retried. |
| `ProjectIDRangeExhausted` | False | Pending | No free ID in the pool's range; retried. The message says how many IDs `LocalVolumes` hold and how many leftover directories hold. Delete volumes, remove the leftover directories or widen the range. |
| `VolumePathOutsidePool` | False | Failed | `spec.path` is not inside the pool's path. |
| `ProjectIDCollision` | False | Failed | The directory carries a different project ID than status records. |
| `VolumeDataMissing` | False | Failed | The directory is gone under a volume that held data. Never recreated silently. |
| `Releasing` | False | Releasing | Teardown in progress. |
| `Released` | False | Releasing | A legacy cleanup record's teardown is done, or its directory was kept because another `LocalVolume` owns it; legacy GC finishes it. |
| `Orphaned` | False | Orphaned | No Node carries the identity. Written by the controller. |

### LocalVolumeNode conditions

| Type | Meaning |
|---|---|
| `Ready` | False when the node cannot serve volumes. The reason names the fault and the message the remedy: `NotXFS`, `QuotaAccountingDisabled` (remount with `prjquota`), `QuotaEnforcementDisabled` (`xfs_quota -x -c 'enable -p'`, no remount), `PoolPathMissing` (the directory does not exist and its parent is not the mount point of an XFS filesystem with project quotas, usually because the filesystem is not mounted), `PoolRootLost` (the directory existed on this node before, or volumes are assigned under it, so the agent does not recreate it), `PoolPathNotADirectory`, `PoolPathInsecureMode` (must be `0700 root:root`, chmod after mounting), `DuplicateNodeIdentity` (two Nodes carry the same identity value), `NodeIdentityUnresolved` (the Node lacks the `nodeIdentityKey` label), `ConflictingNodeIdentityKey` (two pools on this node use different keys). One bad pool fails the whole node. |
| `InodeCapacityOversubscribed` | The sum of volume inode limits exceeds the configured warning percentage of what the filesystem can hold (`inodesMax`, default 100%). A warning; nothing is refused. |
| `CapacityCritical` | Some pool is at or above `highWaterPercent` on blocks or inodes. Level-triggered; the taint carries the hysteresis. |

### Labels, annotations and taints

| Key | On | Set by | Meaning |
|---|---|---|---|
| `localvolume.k8s.maxf.dev/adopt: "true"` | legacy PV | operator | Adopt this PV's directory. |
| `localvolume.k8s.maxf.dev/adopted-at` | legacy PV | controller | Adoption done. |
| `localvolume.k8s.maxf.dev/swap: "true"` | legacy PV | operator | Swap this PV and its PVC onto CSI. |
| `localvolume.k8s.maxf.dev/swapped-at` | replacement PV | controller | Swap done. |
| `localvolume.k8s.maxf.dev/legacy-collecting-at` | legacy PV | controller | Legacy GC is collecting this PV. |
| `localvolume.k8s.maxf.dev/exceeds-request: "true"` (label) | `LocalVolume` | node agent | Mirrors `status.exceedsRequest`; the migration work list. |
| `localvolume.k8s.maxf.dev/enforcement` (label) | `LocalVolume` | operator | `Reject` (default), `GrowToActual`, or `Force` for the next `Enforce` transition. Unknown values are refused. |
| `localvolume.k8s.maxf.dev/overcommit-percent` | PVC | tenant | Requested overcommit, clamped by the pool's `maxOvercommitPercent`. |
| `localvolume.k8s.maxf.dev/node-cleanup` (finalizer) | `LocalVolume` | node agent | Deletion waits for the node to remove the directory. |
| `localvolume.k8s.maxf.dev/out-of-space=<pool>:<effect>` (taint) | Node | controller | The pool named in the value is full. |
| `cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"` (annotation) | Node | controller or operator | Excludes the node from Cluster Autoscaler scale-down. The driver marks its own setting with `localvolume.k8s.maxf.dev/scale-down-protection-by: local-volume-csi` and leaves pre-existing annotations alone. |

The StorageClass parameters `pool`, `overcommitPercent` and
`inodeLimitPerGiB` flow into `LocalVolume.spec` at `CreateVolume`.

### Events

| Reason | On | Type | Emitted when |
|---|---|---|---|
| `VolumeNearFull`, `VolumeFull`, `VolumeUsageRecovered` | PVC, mirrored on the `LocalVolume` | Warning / Normal | Usage crosses a `volumeEventThresholdsPercent` level, up or down. Re-emitted every 30 minutes while held. |
| `PoolNearFull`, `PoolUsageRecovered` | Node, mirrored on the `LocalVolumeNode` | Warning / Normal | Filesystem fullness crosses a `poolEventThresholdsPercent` level. Names the top five consumers. |
| `OutOfSpaceTainted`, `OutOfSpaceTaintRemoved` | Node | Warning / Normal | The taint is applied or removed. |
| `EnforcementRefused`, `StampStalled` | `LocalVolume` | Warning | The node declined to enforce; a walk slice made no progress. |
| `VolumeDataMissing`, `ProjectIDCollision`, `VolumePathOutsidePool` | `LocalVolume` | Warning | The node moved the volume to `Failed`, with the same reason on its condition. |
| `DirectoryKept` | `LocalVolume` | Warning | The volume was deleted, but its directory carries another project ID and was left on disk. |
| `Retained`, `Rebound` | `LocalVolume` | Normal | The retained mark was set or cleared. |
| `Orphaned`, `NodeReturned`, `OrphanReleased` | `LocalVolume` | Warning / Normal / Warning | The orphan mark was set, cleared, or a deletion released. |
| `SwapCaptured`, `SwapClaimDeleted`, `SwapVolumeDeleted`, `SwapReplacementCreated`, `SwapClaimRecreated`, `SwapCompleted`, `SwapWaiting` | `LocalVolume` | Normal | Swap progress; `SwapWaiting` names a precondition not yet met. |
| `ClaimInUse`, `NoStorageClass`, `PoolMissing`, `StampIncomplete`, `ForeignClaim`, other swap refusals | PV until the claim is captured, then `LocalVolume` | Warning | The swap cannot proceed; the message says what to do. |
| Adoption and legacy GC refusals (`PathOutsideEveryPool`, `PoolNotServing`, `NoPoolsOnNode`, `NodeIdentityUnresolved`, `Adopted`, `PathCollision`, `RecordVanished`, `LegacyGCCollecting`) | PV | Warning | The PV was considered and refused. `PolicyRetain` is not evented, only counted. |
| `LegacyCollecting` | PV | Normal | Legacy GC started collecting the PV. |
| GrowToActual outcomes (`GrowToActual`, `StorageClassNotExpandable`, `PVCNotBound`, `PoolOvercommitted`, `InodeRatioClamped`, `InodeCapacityUnpublished`) | `LocalVolume` | Warning | The grow landed, or why it did not, or what it had to compromise on. |

Kubernetes Events expire (by default after an hour). For current state,
check conditions and metrics rather than relying on event history.

### Metrics

All on the controller's `/metrics`. Both replicas export identical values,
so aggregate with `max()`, never `sum()`.

| Series | Labels | Meaning |
|---|---|---|
| `localvolume_used_bytes`, `localvolume_requested_bytes` | `name, pvc_namespace, pvc_name, node, pool` | Per volume. |
| `localvolume_exceeding_request_total` | none | Volumes in phase `Ready` that exceed their request. A gauge despite the name. Non-`Ready` volumes are excluded in both directions. |
| `localvolume_retained_total`, `localvolume_orphaned_total` | none | Volumes with `retainedAt`, respectively `orphanedAt`, set. Gauges. |
| `localvolume_node_capacity_bytes`, `_allocated_bytes`, `_used_bytes`, `_inodes_total`, `_inodes_allocated` | `node` | The `LocalVolumeNode` rollup. |
| `localvolume_pool_filesystem_total_bytes`, `_available_bytes`, `_inodes_total`, `_inodes_free` | `node, pool` | Raw `statfs` per pool. Omitted for a pool whose inspection failed. |
| `localvolume_node_out_of_space` | `node, effect` | 1 while the out-of-space taint stands, read from the Node itself. The alert for a stale taint. |
| `localvolume_legacy_uncollected` | `reason, node` | Legacy PVs legacy GC has refused, by reason. Includes `PolicyRetain`. |
| `localvolume_swap_pending` | `state` | Swaps requested but not complete: `InFlight`, `Wedged`, or a refusal reason. |

### On disk

```
/var/lib/local-volume/default/      pool root, 0700 root:root
├── .meta/
│   ├── pvc-3f2c1b9e-....json       descriptor, one per volume
│   └── pvc-8a41ff02-....json
├── pvc-3f2c1b9e-.../               volume data, 0777 or 2770+setgid
└── pvc-8a41ff02-.../
```

The descriptor is plain JSON with the volume's storage identity and settings:
volume ID, node, pool, path,
requested bytes, inode limit, project ID, provenance, phase, quota mode,
overcommit and claim. Teardown sets its `phase` to `Releasing` before
removing the directory, so a descriptor that says `Releasing` with no
directory is an interrupted delete, and one that says `Ready` with no
directory calls for investigation. The agent maintains these records but
does not scan them to recreate lost `LocalVolume` objects.

`/etc/projects` and `/etc/projid` on the host (mounted at `/host/etc`) are
kept in step with the allocations inside the pool's `projectIDRange`, so
`xfs_quota -x -c 'report -p'` is readable. They are a projection: the
`LocalVolume.status.projectID` field is the source of truth, and lines
outside the pool's range are left alone. Where `/etc` is read-only, as on
Talos, the agent logs this once and stops writing them; quotas are unaffected.
