---
title: Migration from local-path-provisioner
---

## Migration from local-path-provisioner

Bring existing `rancher.io/local-path` volumes under quota accounting without
moving data, then enforce, then, optionally and per volume, swap the PV and
PVC onto this driver's CSI objects at the cost of one pod restart.

Steps 1 to 7 need no restart: the workload keeps running on its old PV
throughout, and stopping after step 7 is a valid state. Step 8 is
the swap. Legacy GC, at the end, is for the volumes you are not migrating.

**Precondition.** The legacy directory must already be on an XFS filesystem
mounted with `prjquota`, inside a `LocalVolumePool` on that node. A stock
local-path-provisioner install writes to `/opt/local-path-provisioner` on the
root filesystem, usually ext4; those volumes cannot be adopted, only copied.
Install this driver and create the pool first. Then `lv-preflight adoptable`
(download it from the [release page](https://github.com/uubk/local-volume-csi/releases),
run it with your kubeconfig) tells you which volumes are adoptable before you
change any of them.

### Step 1: patch `Retain` onto every legacy PV first

```
kubectl patch pv <name> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl get pv -o custom-columns=NAME:.metadata.name,RECLAIM:.spec.persistentVolumeReclaimPolicy
```

Upstream's default is `Delete`, and its deleter runs `rm -rf` on the directory
the moment the PVC goes away. Adoption points at that directory and copies
nothing, so a tenant deleting their PVC during the migration destroys the data.
The agent reports that as `VolumeDataMissing`, but reporting is not
preventing. Do this for every PV you will adopt, before annotating any of them.

### Step 2: adopt

```
kubectl annotate pv <name> localvolume.k8s.maxf.dev/adopt=true
```

Within seconds a `LocalVolume` with the PV's name exists, with
`provenance: Adopted` and `quotaMode: Account`: usage is measured, nothing is
enforced. A refusal shows as a Warning event on the PV (`PathOutsideEveryPool`,
`PoolNotServing`, `NoPoolsOnNode`, `PathCollision`); `lv-preflight adoptable`
shows the same verdict for every legacy PV, annotated or not.

`PathCollision` means another PV or `LocalVolume` on that node uses the same
directory, or one nested with it. If the other object is a stale PV, set it to
`Retain` and delete it; adoption follows within a minute. Do not delete a
`LocalVolume` to resolve this: that erases the directory.

### Step 3: wait for every volume to leave `Stamping`

```
kubectl get localvolumes
```

Existing files are assigned to the project ID one by one, throttled by the
pool's `adoption.stampInodesPerSecond` (default 1000). Usage read mid-walk is
partial, so nothing below is safe while a volume you care about is still
`Stamping`. Neither the webhook nor the node will enforce such a volume,
`Force` or not.

Until the walk reaches a file, renaming or hard-linking it fails with
`Invalid cross-device link` (`EXDEV`). `mv` falls back to copying, but programs
that rename their own files, such as databases and log rotation, see the error.
Adopt their volumes at a quiet time. Symlinks, sockets and FIFOs that existed
before the adoption are never stamped, so renaming them can keep failing;
recreate them instead.

Stuck rather than slow: the `Ready` condition reason `StampStalled` means a
slice runs out of time before it reaches new entries. Raise the pool's budget
(maximum 30):

```
kubectl patch localvolumepool <pool> --type=merge -p '{"spec":{"adoption":{"stampBudgetSeconds":30}}}'
```

### Step 4: read the work list

```
kubectl get localvolumes -l localvolume.k8s.maxf.dev/exceeds-request=true
lv-preflight status
```

The label is maintained by the node agent from `status.exceedsRequest`.
`lv-preflight status` adds the verdict an `Enforce` transition would get right
now (`Allowed`, `UsageExceedsRequest`, or `Indeterminate (...)` for anything not
`Ready`), the shortfall on both axes, and whether `GrowToActual` would be
refused.

### Step 5: resolve every volume on the list

For each adopted volume in `Account` mode, choose one:

- **Shrink the data**, then wait a resync for the label to clear.
- **Let the controller grow it** to cover current usage plus headroom:

  ```
  kubectl label localvolume <name> localvolume.k8s.maxf.dev/enforcement=GrowToActual
  ```

  The label is removed when the grow lands and kept on refusal, so this
  selector is the queue. Move on when it is empty:

  ```
  kubectl get localvolumes -l localvolume.k8s.maxf.dev/enforcement=GrowToActual
  ```

Growing a bound legacy claim needs `allowVolumeExpansion: true` on its
StorageClass. Editing the PVC alone does not change the adopted volume's
`spec.requestedBytes`: its PV is not yet served by the CSI resizer.
If the class disallows expansion, the controller emits a Warning on the
`LocalVolume` (`StorageClassNotExpandable`). Fix the class and the grow retries
within a minute:

```
kubectl patch storageclass <name> -p '{"allowVolumeExpansion":true}'
```

Notes on `GrowToActual`:

- It rounds usage up to the next GiB and adds one more (inodes: next 1024, plus
  1024). A 100 MiB volume that is 50 MiB over becomes 2 GiB. Many small volumes
  can inflate the pool's reservation a lot.
- Overcommitting the pool warns (`PoolOvercommitted`) but does not refuse: the
  bytes are already on disk.
- The PVC patch may trigger a real resize that briefly fails with
  `VolumeResizeFailed` on the tenant's PVC. It self-heals.
- The PVC's `status.capacity` never updates for a legacy hostPath volume. That
  is expected.

### Step 6: switch to `Enforce`

```
kubectl patch localvolume <name> --type=merge -p '{"spec":{"quotaMode":"Enforce"}}'
```

The webhook refuses synchronously, naming the shortfall, for any volume whose
usage still exceeds its request or its inode rating under the default policy.
On success the node applies the limits on its next pass: condition
reason `Provisioned`, `appliedQuotaBytes` non-zero.

The webhook runs at `failurePolicy: Ignore`; the node is the real guard. If a
write gets through, the node refuses with condition reason
`EnforcementRefused` (`Ready: True`, `appliedQuotaBytes: 0`) and a Warning
event. Do not use `kubectl wait --for=condition=Ready` as the signal; check the
reason.

If a patch is refused on inodes right after a grow, wait one resync and retry:
the guard compares against the rating the node last published.

`Force` (`localvolume.k8s.maxf.dev/enforcement=Force`) overrides the usage
comparison only. It can apply a limit below live usage, so writes needing
more blocks or inodes can fail immediately with `ENOSPC`. It never bypasses
the walk-complete check. The node removes the label once the limit is applied;
verify `status.appliedQuotaBytes` and `status.appliedInodeLimit`.

### Step 7: confirm the backlog is drained

Check both usage and enforcement. A volume can fit within its request and
still be in `Account` mode.

1. `max(localvolume_exceeding_request_total)` is `0`. Both controller replicas
   export it; use `max()`, not `sum()`.
2. Each volume you intended to enforce is `Ready`, in `Enforce` mode, with
   nonzero applied limits. Inspect the adopted volumes:

   ```
   kubectl get localvolumes -o jsonpath='{range .items[?(@.spec.provenance=="Adopted")]}{.metadata.name}{"\t"}{.status.phase}{"\t"}{.spec.quotaMode}{"\t"}{.status.appliedQuotaBytes}{"\t"}{.status.appliedInodeLimit}{"\n"}{end}'
   ```

Non-`Ready` volumes are left out of the gauge in both directions, so the gauge
alone can read zero with work outstanding. `Stamping`, `Pending` and
`Releasing` clear on their own; `Retained` needs a rebind or a reclaim
([retained volumes](/docs/runbooks/retained-volumes/)); `Failed` needs
investigation. A `Force`d volume stays on the gauge for as long as it holds
more than it asked for.

### Step 8: swap the objects onto CSI

Optional and per volume. One pod restart. The controller does everything
except scaling the workload down and up.

**8.0 Once per cluster: make sure the CRDs are current.** `helm upgrade`
updates Helm-managed CRDs with `crds.install=true`; otherwise apply the
matching CRDs separately. A stored CRD that predates the `spec.swap` and
`status.stampCompletedAt` fields silently drops both, and every swap then loops
or is refused as `StampIncomplete`.

**8.1 Once per cluster: recreate the StorageClass under this driver**, keeping
the name `local-path` (StatefulSet templates are immutable). Pause creation
of new claims during the gap between deleting the old class and installing
its replacement.

{{< tabs >}}
{{< tab name="Helm" >}}
Set `storageClass.enabled: true` in your values file, so that later upgrades
keep the class:

```
kubectl delete storageclass local-path
helm upgrade local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi --version <version> -n kube-system -f values.yaml
```
{{< /tab >}}
{{< tab name="kustomize" >}}
Remove the [patch that omits the class](/docs/configuration/storage-classes/#the-name-local-path)
from your overlay:

```
kubectl delete storageclass local-path
kubectl apply -k overlay
```
{{< /tab >}}
{{< /tabs >}}

A bound PV does not consult its class at mount time, so running workloads are
unaffected. Do this before requesting any swap: the controller reads the
replacement PV's reclaim policy from the class and refuses with
`NoStorageClass` while it is missing.

**8.2 Annotate the PV.**

```
kubectl annotate pv <name> localvolume.k8s.maxf.dev/swap=true
```

The controller verifies `Retain` on the legacy PV and snapshots the PVC into
`spec.swap` at once, whether the workload is running or not.

**8.3 Scale the workload down.** Until you do, the controller refuses every
pass with a `ClaimInUse` Warning on the `LocalVolume` that names the pods. That
is the expected waiting state, and nothing needs retriggering afterwards.

**8.4 Watch it complete.**

```
kubectl get localvolume <name> -o jsonpath='{.spec.swap.completedAt}{"\n"}'
kubectl get pv <name> -o jsonpath='{.metadata.annotations.localvolume\.k8s\.maxf\.dev/swapped-at}{"\t"}{.spec.csi.driver}{"\t"}{.spec.persistentVolumeReclaimPolicy}{"\n"}'
```

Done means `completedAt` set, `swapped-at` on the PV, and `spec.csi.driver`
reading `localvolume.k8s.maxf.dev`. The replacement PV carries the
StorageClass's reclaim policy, not the `Retain` from step 1; if you want
`Retain`, set it on the class. Progress across the fleet is
`localvolume_swap_pending{state}`. A state that does not change between
scrapes is the thing to look at, since the events explaining it expire.

**8.5 Scale the workload up.**

#### Abandoning a swap

`kubectl delete localvolume` is refused while `spec.swap` is set without
`completedAt`. To abandon a swap, first check whether a PV of that name
exists:

```
kubectl get pv <name>
```

**If a PV of that name exists:** remove the trigger annotation, then clear
`spec.swap`, in that order. Clearing only `spec.swap` restarts the swap.

```
kubectl annotate pv <name> localvolume.k8s.maxf.dev/swap-
kubectl patch localvolume <name> --type=merge -p '{"spec":{"swap":null}}'
```

##### If NO PV of that name exists

You are between the legacy PV being deleted and the replacement being created.
The data is on disk and `spec.swap` is the only thing protecting it: clearing
it releases the delete guard, and the swap cannot be restarted because there is
no PV to annotate. Do not clear it. Read what the swap is waiting for and fix
that instead:

```
kubectl describe localvolume <name>
```

- `PoolMissing`: `spec.poolName` names no pool. Recreate it.
- `SwapWaiting` (gauge state `Wedged`): the volume left `Ready` mid-sequence.
  Get it back to `Ready`.
- `ForeignClaim`: a claim with the captured name exists. Resolve it as
  [described below](#foreignclaim-a-foreign-persistentvolumeclaim-took-the-tenants-name).

The swap resumes on its own within a minute of the cause being fixed.

#### `ForeignClaim`: a foreign PersistentVolumeClaim took the tenant's name

The claim with the recorded name is not the one the swap captured, usually
because a StatefulSet rebuilt it from its template. Check what it is bound to,
and whether the volume's own PV is the legacy one or the replacement:

```
kubectl get pvc -n <namespace> <name> -o jsonpath='{.spec.volumeName}{"\n"}'
kubectl get pv <name> -o jsonpath='{.spec.csi.driver}{"\n"}'
```

**The event is on the PV.** Nothing was captured or changed. Remove the swap
annotation.

**The PV is the legacy one, or does not exist.** The swap will not touch this
claim:

1. Scale the workload down.
2. If the claim is bound and you need its data, set **that** volume's PV to
   `Retain`.
3. Delete the claim. The swap continues from its snapshot.

To keep the claim instead, [abandon the swap](#abandoning-a-swap), but only
while the legacy PV still exists.

**The PV is the replacement, and the claim is bound to it.** The swap stops
rather than lose the captured labels and annotations. In this order:

```
kubectl patch pv <name> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl scale statefulset -n <namespace> <workload> --replicas=0
kubectl delete pvc -n <namespace> <name>
kubectl patch pv <name> --type=json -p '[{"op":"remove","path":"/spec/claimRef/uid"}]'
```

The first command matters: the replacement PV is usually `Delete`, and deleting
its bound claim under `Delete` destroys the data. The last command is required
too: the binder wrote the foreign claim's UID into the PV, and without removing
it the recreated claim stays `Pending` forever with `FailedBinding`. The swap
then completes on its next pass. Restore the reclaim policy afterwards if
`Retain` was not what you wanted.

To keep the foreign claim instead, clear `spec.swap`. The PV exists and is
`Bound`, so that is safe here.

### Troubleshooting: `VolumeDataMissing`

The node found no directory at `spec.path`. The volume is `Failed` and stays
so; nothing is recreated, because an empty volume handed to a workload that
expects its data is worse than a refused mount. The pool passed inspection,
but verify that the expected filesystem is mounted before treating the data
as lost.

The usual cause is a PVC deleted before step 1 was done for its PV. Recovering
the data is outside the driver (a backup). What the driver offers is getting
the record out of the way:

1. Confirm on the node that the directory is gone, and find out why.
2. Check for a PV of the same name. If it is `Bound`, `Available` or `Pending`
   with a claim, the delete guard refuses: delete the PVC first (or the PV, if
   `Available`).
3. **If you will restore from backup, delete the `LocalVolume` before
   restoring anything to the path.** Deleting it removes whatever is at
   `spec.path`, unless that directory carries another project ID.
4. `kubectl delete localvolume <name>`. It tolerates the missing directory. It
   still waits if the pool's filesystem is not mounted.
5. Re-adopt after the restore (step 2), or provision a new volume for the
   tenant.

### Legacy GC

For `Released` `rancher.io/local-path` PVs you are **not** adopting. It lets
you remove local-path-provisioner on day one without stranding those PVs and
their directories. It is separate from step 1: `Retain` protects what you
adopt; GC collects what you leave on `Delete`.

Off by default. Opt in per pool:

```
kubectl patch localvolumepool <name> --type=merge -p '{"spec":{"legacyGCPolicy":"Delete"}}'
```

GC only touches a directory inside a configured pool on the resolved node. It
refuses, with a Warning on the PV, when the path is outside every pool, when a
`LocalVolume` already describes the PV, or when another PV or volume resolves
to the same path on the same node. `PathOutsideEveryPool` on every legacy PV is
the normal outcome for a stock install on ext4, not a fault.

Progress: `localvolume_legacy_uncollected{reason,node}` counts what is refused,
including `PolicyRetain` (the default, which is counted but not evented).
Collections in flight or stuck show up as cleanup records:

```
kubectl get localvolumes -o jsonpath='{range .items[?(@.spec.legacyCleanup==true)]}{.metadata.name}{"\n"}{end}'
```

A record that vanished before reporting its directory removed (a finalizer
cleared by hand) leaves GC refusing with `RecordVanished`. Remove the PV's
`localvolume.k8s.maxf.dev/legacy-collecting-at` annotation to start over, or
delete the PV yourself once the directory is confirmed gone. A record whose
node is gone belongs to the [orphaned volumes runbook](/docs/runbooks/orphaned-volumes/).

### Quick reference

| Action | Command |
|---|---|
| Patch reclaim policy before adopting | `kubectl patch pv <name> -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'` |
| What would adoption say? | `lv-preflight adoptable` |
| Adopt | `kubectl annotate pv <name> localvolume.k8s.maxf.dev/adopt=true` |
| Phases and usage | `kubectl get localvolumes` |
| Raise the stamping budget | `kubectl patch localvolumepool <pool> --type=merge -p '{"spec":{"adoption":{"stampBudgetSeconds":30}}}'` |
| The work list | `kubectl get localvolumes -l localvolume.k8s.maxf.dev/exceeds-request=true` |
| Verdicts and shortfalls | `lv-preflight status` |
| Grow one adopted volume on the list | `kubectl label localvolume <name> localvolume.k8s.maxf.dev/enforcement=GrowToActual` |
| Grows still outstanding | `kubectl get localvolumes -l localvolume.k8s.maxf.dev/enforcement=GrowToActual` |
| Allow expansion on the legacy class | `kubectl patch storageclass <name> -p '{"allowVolumeExpansion":true}'` |
| Enforce one volume | `kubectl patch localvolume <name> --type=merge -p '{"spec":{"quotaMode":"Enforce"}}'` |
| Anything not `Ready`? | `kubectl get localvolumes -o jsonpath='{range .items[?(@.status.phase!="Ready")]}{.metadata.name}{"\t"}{.status.phase}{"\n"}{end}'` |
| Swap one volume | `kubectl annotate pv <name> localvolume.k8s.maxf.dev/swap=true` |
| Has the swap finished? | `kubectl get localvolume <name> -o jsonpath='{.spec.swap.completedAt}{"\n"}'` |
| Before abandoning a swap | `kubectl get pv <name>`; `NotFound` means do not clear `spec.swap` |
| Abandon a swap (PV present) | `kubectl annotate pv <name> localvolume.k8s.maxf.dev/swap-` then `kubectl patch localvolume <name> --type=merge -p '{"spec":{"swap":null}}'` |
| Opt a pool into legacy GC | `kubectl patch localvolumepool <name> --type=merge -p '{"spec":{"legacyGCPolicy":"Delete"}}'` |

| Label or annotation | On | Meaning |
|---|---|---|
| `localvolume.k8s.maxf.dev/adopt: "true"` | legacy PV | Adopt. |
| `localvolume.k8s.maxf.dev/exceeds-request: "true"` | `LocalVolume` | Set by the node agent; the work list. |
| `localvolume.k8s.maxf.dev/enforcement` | `LocalVolume` | `Reject` (default), `GrowToActual` or `Force`. Case-sensitive; other values are refused. |
| `localvolume.k8s.maxf.dev/swap: "true"` | legacy PV | Swap. |
| `localvolume.k8s.maxf.dev/swapped-at` | replacement PV | Swap done. |

| Metric | Meaning |
|---|---|
| `localvolume_exceeding_request_total` | `Ready` volumes over their request. Aggregate with `max()`. |
| `localvolume_used_bytes`, `localvolume_requested_bytes` | Per volume, for drilling into one straggler. |
| `localvolume_swap_pending{state}` | Swaps not yet complete, by state or refusal. |
| `localvolume_legacy_uncollected{reason,node}` | Legacy PVs GC has refused, by reason. |
