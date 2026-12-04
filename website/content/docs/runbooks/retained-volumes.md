---
title: Retained volumes
---

## Retained volumes

A `LocalVolume` whose PersistentVolume is `Released` and which nothing is
going to delete: its claim was deleted under `reclaimPolicy: Retain`, or its
PV was not provisioned by this driver (an adopted volume that has not been
swapped yet). The data, the directory and the project ID all stay, and the
volume keeps its full reservation against the pool.

This applies to any volume, migrated or not. A `Retain` StorageClass produces
these in normal operation.

### 1. Recognise

```
kubectl get localvolumes        # PHASE Retained
kubectl get localvolumes -o jsonpath='{range .items[?(@.status.retainedAt)]}{.metadata.name}{"\t"}{.status.formerClaim.namespace}/{.status.formerClaim.name}{"\t"}{.status.retainedAt}{"\n"}{end}'
```

`status.retainedAt` is authoritative; the phase follows it one agent reconcile
later, or after a node outage. `status.formerClaim` records who owned the
data. The `Ready` condition stays `True`: the volume is healthy, only
unclaimed. `localvolume_retained_total` counts them (a gauge; aggregate with
`max()`).

`retainedAt` holds the PV's release time on Kubernetes 1.29 and later, and the
time the controller noticed on older clusters.

### 2. Hand the data to a new claim (rebind)

Clear the PV's claim reference so it becomes `Available`, then create a PVC
that names the PV:

```
kubectl patch pv <name> -p '{"spec":{"claimRef":null}}'
```

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: <new name>
  namespace: <namespace>
spec:
  volumeName: <pv name>
  storageClassName: <the same class as before>
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: <the PV's capacity, or less>
```

The PVC binds immediately (naming `volumeName` skips `WaitForFirstConsumer`).
The mark clears and the phase returns to `Ready` within seconds; `spec.claim`
follows the new claim.

Two things to know:

- **While the PV is `Available`, any unbound claim of matching class and size
  can take it**, including one the scheduler binds later when some pod is
  placed. Create the PVC right after the patch. To reserve the PV for one
  specific claim, remove only the UID, which keeps the namespace and name
  pre-bound:

  ```
  kubectl patch pv <name> --type=json -p '[{"op":"remove","path":"/spec/claimRef/uid"}]'
  ```

  The new PVC must then use exactly that namespace and name.
- **The request must not exceed the PV's capacity.** A larger request leaves
  the PVC `Pending` with a `VolumeMismatch` event, and nothing retries it.
  Delete it and recreate it smaller.

### 3. Reclaim the space

Two routes. Both destroy the data.

**Route one: delete the `LocalVolume`.** The node removes the directory and
releases the project ID. The PV is left behind as a `Released` record; delete
it separately.

```
kubectl delete localvolume <name>
kubectl delete pv <name>
```

**Route two: let the provisioner do it.** Switch the PV to `Delete`; the
ordinary deletion path removes both objects.

```
kubectl patch pv <name> -p '{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}'
```

Route two works for PVs served by this CSI driver. For an adopted volume that
has not been swapped, keep the legacy PV on `Retain` and use route one.
Changing it to `Delete` does not hand it to the CSI provisioner: an installed
legacy provisioner may delete the directory, or the PV may remain `Released`
and the `LocalVolume` marked retained.

### 4. The delete guard

`kubectl delete localvolume` is refused while the PV is `Bound`, `Available`
(a rebind in progress) or `Pending` with a claim, and while a migration swap is
in flight. A retained volume's PV is `Released`, so the delete is allowed. A
refusal on `Available` means a rebind was started: finish it, or delete the PV.

### 5. Interaction with migration

A swap is refused on a `Retained` volume (`NotReady`); rebind first. A volume
in the middle of a swap is never marked retained, even though its legacy PV
briefly meets the definition.
