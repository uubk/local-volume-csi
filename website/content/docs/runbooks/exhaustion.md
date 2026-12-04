---
title: Filesystem exhaustion
---

## Filesystem exhaustion

A pool's filesystem is full or close to it. Volumes that are inside their
own limits start failing writes with `ENOSPC`, and the node may carry the
`localvolume.k8s.maxf.dev/out-of-space` taint.

### 1. Volume full or pool full?

Both look like `ENOSPC` to the application. The driver's events tell them
apart:

| | Event | Where | What to do |
|---|---|---|---|
| One volume is near or over its rating | `VolumeNearFull`, `VolumeFull` | `kubectl -n <ns> describe pvc <name>` | Compare `status.usedBytes` and `status.inodesUsed` with `appliedQuotaBytes` and `appliedInodeLimit` in the same status. At an enforced limit, grow the PVC or free data. In `Account` mode these events are warnings, not evidence of a quota blocking writes. |
| The pool's filesystem is full | `PoolNearFull`, `OutOfSpaceTainted` | `kubectl describe node <node>` | This runbook. |

Persistent signals, once the events have expired: `CapacityCritical: True` on
the `LocalVolumeNode`, and `localvolume_pool_filesystem_available_bytes{node,pool}`
on the controller's `/metrics`.

### 2. What the driver has already done

It depends on the pool's `spec.exhaustion.outOfSpacePolicy`:

- `Disabled` (default): events, the condition and the metrics. Nothing else.
- `NoSchedule`: the node is tainted at `highWaterPercent` (default 95). New
  pods without a toleration cannot land; running pods keep running and writing.
- `NoExecute`: the same taint with effect `NoExecute`. Pods that do not
  tolerate it are deleted (their grace period is honoured, PodDisruptionBudgets
  are not). They do not move: their PVCs are pinned to this node, so the
  replacements stay `Pending` until the taint is gone.

Normally the controller removes the taint once every taint-enabled pool has
usable measurements and is at or below its `lowWaterPercent` (default 85), and the longest configured
`minTaintDurationSeconds` (default 300) has passed since the taint was added.
Removing it by hand while a pool is above high water only lasts until the
next pass.

The taint goes at once, without that delay, when no pool that can taint is left
on the node: tainting is disabled on all of them, or the pools were deleted or
no longer select the node. If no pool selects the node and its agent has stopped
reporting (three minutes by default), the controller keeps the taint. Remove it
by hand:

```
kubectl taint node <node> localvolume.k8s.maxf.dev/out-of-space-
```

Independently of tainting, the controller sets the Node annotation
`cluster-autoscaler.kubernetes.io/scale-down-disabled: "true"` while the node
hosts volumes, unless an operator already set the annotation. Cluster Autoscaler
honours `"true"`; if you set another value, the driver leaves it unchanged.
After the last volume leaves, the driver removes only its own protection.

### 3. Recover

1. **Find the consumers.** The `OutOfSpaceTainted` or `PoolNearFull` event on
   the Node lists the top five with claim, size, reclaim policy and
   provenance, plus any terminating pod still holding a claim. For the full list:

   ```
   lv-preflight --node <node> consumers
   ```

   Retained volumes are listed first. An unclaimed volume may still contain
   data its owner needs. Before deleting anything, confirm with the owner
   that the data can be discarded or restored from backup.
2. **Stop the workload** so it cannot recreate pods or claims during cleanup.
   Remove any remaining pods using the claim, including terminal pods (trap 1).
3. **Delete the PVC** if it still exists. With PV reclaim policy `Retain`,
   wait for the PV to become `Released`, then delete the `LocalVolume`
   to erase the data (trap 2):

   ```
   kubectl delete localvolume <name>
   ```

4. **Wait for cleanup.** `DeleteVolume` requests it for a CSI PV with policy
   `Delete`; under `Retain`, the manual deletion requests it. The node agent
   removes the directory and clears its finalizer. Check free space on the
   agent's next pass, normally within a minute.
5. **Confirm recovery before restarting the workload.** Check free blocks
   and inodes, and, if the node was tainted, look for `OutOfSpaceTaintRemoved`
   after the dwell. A StatefulSet that recreates a deleted PVC from its
   template gets an empty volume; restore data if needed.

### 4. Traps

1. **A terminated pod holds the claim.** Kubernetes counts any pod with
   `spec.nodeName` set as using the claim, whatever its phase. A `Succeeded`,
   `Failed` or `Evicted` pod that references the PVC keeps it `Terminating`
   forever. The Node event names such pods; delete them.
2. **`reclaimPolicy: Retain` frees nothing.** Deleting the PVC leaves the
   directory and the volume becomes `Retained`. Reclaim it with
   `kubectl delete localvolume <name>` ([retained volumes](/docs/runbooks/retained-volumes/)).
   Every volume patched to `Retain` for a migration is in this class.
3. **Adopted volumes hold migrated production data.** They are marked
   `ADOPTED` in the report. Look before you delete.
4. **Deleted-but-open files free nothing** until the process holding them
   exits. If free space does not move after a delete, restart the pod.

Other levers: `xfs_growfs` grows the filesystem online (XFS never shrinks), and
switching a volume from `Account` to `Enforce` caps its growth but reclaims
nothing.

Recovery restores service; it does not fix the cause. If overcommit drove it,
compare `localvolume_node_allocated_bytes` with `localvolume_node_capacity_bytes`
and expect a repeat. If one tenant filling a shared pool drove it, capped
sibling pools can keep room for other workloads when limits are enforced,
there is no overcommit, and the combined caps fit the usable filesystem
([Pools](/docs/configuration/pools/#several-pools-on-one-filesystem)).

### 5. If the pool shares the root filesystem

kubelet sees `nodefs` pressure, taints `node.kubernetes.io/disk-pressure`,
removes images and dead containers, and evicts pods. Eviction does not
reclaim PV data and can leave `Evicted` pod objects behind,
which is trap 1. Both taints can stand at once; the driver never writes
kubelet's key. Put the pool on a filesystem that is not the root one.

### 6. After `helm uninstall`

The taint and scale-down protection can outlive the release. Remove the driver's
taint if it is no longer needed. Remove the two annotations only if
`localvolume.k8s.maxf.dev/scale-down-protection-by` is `local-volume-csi`
and the node no longer holds data that needs protection:

```
kubectl taint node <node> localvolume.k8s.maxf.dev/out-of-space-
kubectl annotate node <node> cluster-autoscaler.kubernetes.io/scale-down-disabled- localvolume.k8s.maxf.dev/scale-down-protection-by-
```
