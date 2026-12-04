---
title: Data flows
weight: 2
---

## Data flows

Each of the following flow lists the components in action order.
For timings: the node agent reconciles every volume and every pool once a minute; the controller reacts to watch events
within seconds (in theory).

### Provisioning a volume

```mermaid
sequenceDiagram
  autonumber
  participant S as scheduler
  participant P as external-provisioner
  participant C as controller
  participant API as API server
  participant A as node-agent on node X
  participant K as kubelet on node X

  Note over S: pod uses a PVC of a WaitForFirstConsumer class
  S->>API: annotate PVC with selected-node X
  P->>C: CreateVolume(pvc-uid, size, preferred topology X)
  C->>API: resolve pool from request parameters, check LocalVolumeNode X
  alt node not Ready, not reporting, or allocatableBytes below the reservation
    C-->>P: ResourceExhausted
    P->>API: clear selected-node, and the scheduler tries another node
  end
  C->>API: create LocalVolume (nodeID X, pool, path, requestedBytes, quotaMode)
  API-->>A: watch event, spec.nodeID matches
  A->>A: allocate project ID, mkdir, stamp project ID, set limits
  A->>API: status.phase Ready, projectID, appliedQuotaBytes
  C-->>P: volume with accessible_topology X
  P->>API: create PV with nodeAffinity X, bind PVC
  K->>A: NodePublishVolume
  A->>K: bind mount of spec.path at the pod's target path
```

The controller waits for `Ready` until the caller's deadline (60 s by
default if the caller sets no deadline). If the agent has not converged
by then the call returns `DeadlineExceeded`; the provisioner retries and
finds the `LocalVolume` already there, so a retry never places a volume
twice.

Where it can possibly hang:

- **PVC stays `Pending` with no PV.** `kubectl describe pvc` shows the
  provisioner's last error. `InvalidArgument` with “pool ... does not exist”
  means the StorageClass's `pool` parameter names no `LocalVolumePool`.
  `ResourceExhausted` means the selected node could not serve the request.
- **`LocalVolume` stays `Pending`.** Its `Ready` condition reason should state why:
  `PoolNotFound`, `FilesystemError` or `ProjectIDRangeExhausted`. The agent
  retries these issues on its own.
- **Pod stays `ContainerCreating`.** Check the node identity and the volume
  phase. `NodePublishVolume` needs the volume to belong to this node and
  be `Ready` or `Retained`; kubelet retries failed mounts.

### Mounting and reading usage

`NodePublishVolume` is a bind mount of the volume directory into the pod's
target path. Publishing checks the target is not already a mount point, so
kubelet retries cannot stack mounts. `NodeUnpublishVolume` unmounts and
removes the target with `rmdir`, never recursively, so a mount that did not
come off cannot take the data with it. Nothing on this path deletes data.

If the pod sets `fsGroup`, the agent applies it itself (`chgrp <gid>`,
`chmod 2770`): kubelet does no recursive chown. Without an fsGroup the
directory is `0777`, contained by the pool root being `0700`.

`NodeGetVolumeStats` gets its data from `quotactl` on the project ID, which works
in both `Account` mode as well as in `Enforce` mode - this is what then feeds the
`kubelet_volume_stats_*` per PVC.

### The measurement loop

```mermaid
flowchart LR
  A["node-agent, every 60 s"]
  A -- "statfs per pool" --> LVN["LocalVolumeNode.status<br/>capacity, CapacityCritical"]
  A -- "quotactl per volume" --> LV["LocalVolume.status<br/>usedBytes, inodesUsed, exceedsRequest"]
  LVN --> EX["controller: exhaustion reconciler"]
  EX -- "VolumeNearFull, VolumeFull" --> PVC["tenant's PVC"]
  EX -- "PoolNearFull, taint, scale-down annotation" --> N["Node"]
  LVN --> GC["controller: GetCapacity"]
  GC --> P["external-provisioner"]
  P --> CSC["CSIStorageCapacity"]
  CSC --> S["scheduler"]
  LV --> M["controller: /metrics"]
  LVN --> M
```

The exhaustion reconciler has no timer of its own. `LocalVolumeNode` writes
supply fresh measurements; Node changes, pool edits, and volume creation or
deletion can also trigger a decision using the last measurements. By
default, `CreateVolume` treats a node whose `observedAt` is more than three
minutes old as not reporting.

### Expanding a volume

```mermaid
sequenceDiagram
  autonumber
  participant U as user
  participant R as external-resizer
  participant C as controller
  participant API as API server
  participant K as kubelet
  participant A as node-agent

  U->>API: raise PVC spec.resources.requests.storage
  R->>C: ControllerExpandVolume(new requested size)
  C->>API: check pool room for the delta, patch LocalVolume spec.requestedBytes
  C-->>R: node_expansion_required
  K->>A: NodeExpandVolume
  A->>A: wait for status.observedGeneration to catch up and phase Ready or Retained
  A-->>K: done, and PVC status.capacity is updated
```

The agent applies the new block limit and re-derives the inode limit on its
next reconcile of the changed spec. In `Account` mode nothing is applied and
the request is simply recorded. Shrinking is refused.

### Deleting a volume

```mermaid
sequenceDiagram
  autonumber
  participant U as user
  participant API as API server
  participant P as external-provisioner
  participant C as controller
  participant A as node-agent

  U->>API: delete PVC
  API->>API: PV goes Released (reclaimPolicy Delete)
  P->>C: DeleteVolume
  C->>API: delete LocalVolume, which the node-cleanup finalizer holds
  API-->>A: watch event, deletionTimestamp set
  A->>A: mark descriptor Releasing, remove directory, clear project limits
  A->>API: remove the finalizer, and the object is gone
  C-->>P: success
  P->>API: delete PV
```

If the node is down, the finalizer holds the `LocalVolume` with a
`deletionTimestamp`; its phase may still show the last state the agent
reported. `DeleteVolume` times out while cleanup is outstanding. That is
deliberate: the driver never reports data deleted that it could not delete.
If the Node object itself is gone, the orphan reaper takes over (see the
[orphaned volumes runbook](/docs/runbooks/orphaned-volumes/)).

Under `reclaimPolicy: Retain` step 3 never happens. The retained reconciler
marks the `LocalVolume` `Retained` and the data stays until an operator
deletes the `LocalVolume` (see the
[retained volumes runbook](/docs/runbooks/retained-volumes/)).

### Filesystem exhaustion

The node agent measures; the controller decides and writes the Node.

```mermaid
flowchart TD
  M["node-agent: statfs per pool"] --> C{"fullness vs. the pool's marks"}
  C -- "at or above highWaterPercent" --> D["demand the taint<br/>CapacityCritical True"]
  C -- "between the marks" --> H["hold a standing taint"]
  C -- "at or below lowWaterPercent" --> R["release, once minTaintDurationSeconds has passed"]
  D --> T["controller: taint localvolume.k8s.maxf.dev/out-of-space<br/>effect per outOfSpacePolicy"]
  H --> T
  R --> X["controller: remove the taint"]
  T --> E["events: PoolNearFull on the Node<br/>OutOfSpaceTainted with the top consumers"]
```

Per-volume events (`VolumeNearFull`, `VolumeFull`) go to the tenant's PVC
and are independent of the pool's state. A volume hitting its own quota is
the system working; a pool filling is a fault. Both look like `ENOSPC` to
the application; compare the events and usage with the volume's applied
limits and the pool's free blocks and inodes. The
[exhaustion runbook](/docs/runbooks/exhaustion/) covers recovery.

### Migrating from local-path-provisioner

Adoption and enforcement touch only the node's filesystem; the workload
keeps running on its old PV. The swap is the one step with a pod restart.

```mermaid
sequenceDiagram
  autonumber
  participant O as operator
  participant API as API server
  participant C as controller
  participant A as node-agent

  O->>API: patch legacy PV reclaimPolicy Retain
  O->>API: annotate PV localvolume.k8s.maxf.dev/adopt=true
  C->>API: create LocalVolume (Adopted, Account, path from the PV)
  A->>A: allocate project ID, walk the tree in slices (phase Stamping)
  A->>API: phase Ready, usedBytes, exceeds-request label
  O->>O: resolve volumes over their request (shrink data or use GrowToActual)
  O->>API: patch LocalVolume quotaMode Enforce
  Note over API,C: the enforcement webhook refuses if usage still exceeds the limit
  A->>A: apply the limits
  O->>API: annotate PV localvolume.k8s.maxf.dev/swap=true, scale the workload down
  C->>API: capture the PVC, delete PVC and legacy PV, create a CSI PV, recreate the PVC
  O->>API: scale the workload up
```

Legacy GC is separate: for `Released` `rancher.io/local-path` PVs nobody is
adopting, `legacyGCPolicy: Delete` has the controller create a cleanup
`LocalVolume`, the node agent remove the directory, and the controller delete
the PV. The [migration runbook](/docs/runbooks/migration/) is the procedure.
