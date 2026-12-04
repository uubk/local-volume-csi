---
title: Pools
weight: 1
---

## Pools

A `LocalVolumePool` names a directory that volumes are created in, on every
node that hosts it. Nothing happens until a Pool exists: a PVC stays `Pending`
with `PoolNotFound`.

### Prepare the directory

On each storage node, use a dedicated XFS filesystem if possible. For an
already formatted device that is **not mounted**, run the following as root,
substituting its device path for `/dev/DEVICE`. Use an empty mount point.

```console
mkdir -p /var/lib/local-volume
mount -t xfs -o prjquota /dev/DEVICE /var/lib/local-volume
```

If the filesystem is already mounted, do not mount over it. Confirm the
source and mount options, then check that project quota accounting and
enforcement are both `ON` before creating the pool directory:

```console
findmnt --mountpoint /var/lib/local-volume -o SOURCE,FSTYPE,OPTIONS
xfs_quota -x -c 'state -p' /var/lib/local-volume
install -d -o root -g root -m 0700 /var/lib/local-volume/default
```

Persist the mount and its `prjquota` option in your node's fstab
so the same filesystem backs the pool after a reboot. Enabling accounting on a
live filesystem requires an unmount and fresh mount; drain workloads first.

- **The pool root must be `0700 root:root`.** Otherwise the node reports
  `Ready: False` with `PoolPathInsecureMode`. A plain `mkdir -p` gives `0755`.
- **Use a subdirectory of the mount, not the mount point.** `spec.path` is
  immutable and pools cannot nest, so a pool on the mount point can never get
  a [second pool beside it](#several-pools-on-one-filesystem).
- **The agent never creates the directory.** A node where it is missing
  reports `PoolPathMissing`; usually the filesystem did not mount. Fix the
  mount and the next pass picks it up, no restart needed.

### Create the pool

Create it once the controller is Ready.

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
pool:
  enabled: true
  path: /var/lib/local-volume/default
```

This is the second command of the [install](/docs/install/helm/).
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# pool.yaml
apiVersion: localvolume.k8s.maxf.dev/v1alpha1
kind: LocalVolumePool
metadata:
  name: default
spec:
  path: /var/lib/local-volume/default
  projectIDRange:
    start: 100000
    end: 199999
```

Add `pool.yaml` to the `resources` of your kustomization and apply again.
{{< /tab >}}
{{< /tabs >}}

The shipped StorageClass `local-path` points at the pool named `default`.

### Clusters where only some nodes host volumes

On heterogeneous clusters, limit the pool to the nodes that carry the
filesystem. Without a selector every node is expected to carry it, and the
ones that do not report `PoolPathMissing`.

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
pool:
  nodeSelector:
    node-role/storage: "true"
```

Use a values file here: `--set` would render the value as a boolean, which
a label selector refuses.
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# pool.yaml
spec:
  nodeSelector:
    node-role/storage: "true"
```
{{< /tab >}}
{{< /tabs >}}

The node agent still runs on every node. One on a node no pool selects
serves nothing and says so, so narrowing the DaemonSet is optional and only
saves a pod per idle node. If you do, keep the two selections in step: a
pool on a node without an agent will not work correctly.

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
node:
  nodeSelector:
    node-role/storage: "true"
```

`node.affinity` takes a full affinity, for what label equality cannot
express.
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# kustomization.yaml
patches:
  - target:
      kind: DaemonSet
      name: local-volume-csi-node
    patch: |
      - op: add
        path: /spec/template/spec/nodeSelector
        value:
          node-role/storage: "true"
```
{{< /tab >}}
{{< /tabs >}}

### Several pools on one filesystem

One filesystem can carry more than one pool, and that can be used to
'reserve' space for failover concerns. The fundamental idea is that you cap
a pool's size and then add a separate one. The layout is multiple
directories under one mount - nesting is not allowed.

Example: with the filesystem mounted at `/var/lib/local-volume`,
`mkdir -m 0700` one directory per pool as root and then apply the pools. On
a 1 TiB disk:

```yaml
apiVersion: localvolume.k8s.maxf.dev/v1alpha1
kind: LocalVolumePool
metadata:
  name: general
spec:
  path: /var/lib/local-volume/general
  capacityBytes: 966367641600   # 900 GiB
  projectIDRange:
    start: 100000
    end: 199999
---
apiVersion: localvolume.k8s.maxf.dev/v1alpha1
kind: LocalVolumePool
metadata:
  name: reserved
spec:
  path: /var/lib/local-volume/reserved
  capacityBytes: 107374182400   # 100 GiB
  projectIDRange:
    start: 200000
    end: 209999
```

And then a storage class for the second pool:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: local-path-reserved
provisioner: localvolume.k8s.maxf.dev
volumeBindingMode: WaitForFirstConsumer
parameters:
  pool: reserved
```

{{< tabs >}}
{{< tab name="Helm" >}}
The chart renders exactly one pool, so let it be `general` and apply
`reserved` and its StorageClass yourself:

```yaml
pool:
  enabled: true
  name: general
  path: /var/lib/local-volume/general
  capacityBytes: 966367641600
storageClass:
  pool: general
```
{{< /tab >}}
{{< tab name="kustomize" >}}
Both pools are your own manifests. Point the shipped storage class at `general`:

```yaml
# kustomization.yaml
patches:
  - target:
      kind: StorageClass
      name: local-path
    patch: |
      - op: replace
        path: /parameters/pool
        value: general
```
{{< /tab >}}
{{< /tabs >}}

Two rules for pools that share a filesystem:

- **Set `capacityBytes` on every one of them**, and keep the sum below the
  filesystem's size. `0`, the default, means the whole filesystem, and pools
  know nothing of each other's reservations: two uncapped pools can together
  promise to book twice your physical capacity. `kubectl get localvolumenodes` then shows
  `ALLOCATED` above `CAPACITY`.
- **Give each its own `projectIDRange`**, disjoint from the other pools' and
  from anything else that allocates project IDs on that filesystem, such as
  containerd's overlay quotas or kubelet's fsquota. Project IDs are per
  filesystem, not per pool.
