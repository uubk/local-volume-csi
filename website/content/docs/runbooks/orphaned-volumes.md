---
title: Orphaned volumes
---

## Orphaned volumes

A `LocalVolume` whose node is gone: no Node object carries the pool's
`nodeIdentityKey` label (default `kubernetes.io/hostname`) with the volume's
`spec.nodeID` as its value. The controller marks it, holds it, and deletes
nothing on its own.

### 1. Recognise

```
kubectl get localvolumes -o custom-columns='NAME:.metadata.name,NODE:.spec.nodeID,POOL:.spec.poolName,PHASE:.status.phase,ORPHANED:.status.orphanedAt,DELETING:.metadata.deletionTimestamp'
```

`status.orphanedAt` is authoritative; the phase reads `Orphaned` and the
`Ready` condition names the missing identity. `localvolume_orphaned_total`
counts them. The mark is immediate (it comes from a Node watch) and
reversible.

Not orphans: a node that is `NotReady` (the object exists, the volumes wait),
a node the pool no longer selects (`PoolNotFound` on the volume), two nodes
with the same identity value (`DuplicateNodeIdentity` on both; relabel one), a
deleted pool (recreate it).

### 2. What happens to deletions

A PVC deleted under PV reclaim policy `Delete` takes the ordinary path until the `node-cleanup`
finalizer, which no node will clear. `DeleteVolume` keeps failing and the PV
stays `Released`. Then, per the pool's `orphanPolicy`:

- `Retain` (default): held indefinitely. Release by hand, section 3.
- `Delete`: once the volume has been orphaned for `orphanGracePeriod`
  (default `1h`, counted from `orphanedAt`), the controller removes the
  finalizer of a volume whose deletion was already requested. Nothing else is
  deleted; a marked volume nobody is deleting stays. For a legacy GC cleanup
  record, the reaper sets `status.releasedAt` instead, so legacy GC can finish
  the PV and remove the finalizer. Neither path erases a disk that is offline.

```
kubectl patch localvolumepool <pool> --type=merge -p '{"spec":{"orphanPolicy":"Delete","orphanGracePeriod":"2h"}}'
```

Set the grace to how long a node can be away and still come back with its
disk. A node returning after the grace finds its in-flight deletions gone and
the directories still on disk; nothing recovers those automatically. Their
project IDs are not given to new volumes while the directories exist.

### 3. Release one by hand

Only once the data really is gone with the node, and only on a volume that
already has a `deletionTimestamp`. If it does not, first follow the normal
reclamation procedure for its PV policy. Inspect the finalizers:

```
kubectl get localvolume <name> -o jsonpath='{.metadata.deletionTimestamp}{"\n"}{.metadata.finalizers}{"\n"}'
```

Remove only the driver's finalizer. This example tests that it is at index
zero before removing it; if necessary, use its actual index in both paths:

```
kubectl patch localvolume <name> --type=json -p '[{"op":"test","path":"/metadata/finalizers/0","value":"localvolume.k8s.maxf.dev/node-cleanup"},{"op":"remove","path":"/metadata/finalizers/0"}]'
```

Once all finalizers clear, the object disappears. For a CSI PV with reclaim
policy `Delete`, `DeleteVolume` then succeeds on retry and the PV is deleted.

For a legacy GC cleanup record (`spec.legacyCleanup: true`), also delete the
stranded PV yourself, or remove its
`localvolume.k8s.maxf.dev/legacy-collecting-at` annotation so GC starts over
when a node is back.

### 4. When the node comes back

Any Node carrying the identity again clears the mark. The agent re-derives the
phase from the disk on its first pass: directory present, back to `Ready` (or
`Retained`); directory absent under a volume that was provisioned before,
`Failed` with `VolumeDataMissing`, and nothing is recreated. Until that first pass, mounts of the volume are refused and
kubelet retries.

### 5. Do not delete a live Node object

A running kubelet does not re-register after its Node object is deleted; its
status updates just fail. The controller marks the node's volumes within
seconds, pod garbage collection removes every pod bound to the node about a
minute later (the node agent included), and under `Delete` the grace clock
starts. Restarting the kubelet is what recreates the Node. Cordon and drain
instead.

Relabelling a node's identity value has the same effect on its volumes.
`nodeIdentityKey` is immutable on the pool for that reason.

### 6. Interactions

- `kubectl delete localvolume` on an orphan is refused while its PV is `Bound`.
  Delete the PVC first.
- A swap in flight on a vanished node waits. Abandoning it is covered in the
  [migration runbook](/docs/runbooks/migration/).
- A retained volume whose node vanishes reads `Orphaned` with both marks set;
  the returning agent re-derives `Retained`.
