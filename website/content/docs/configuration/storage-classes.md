---
title: Storage classes
weight: 2
---

## Storage classes

A StorageClass maps to exactly one pool through `parameters.pool`. Both
install routes ship one class, `local-path`, pointing at the pool `default`.
Neither route creates that pool by default. Create it before provisioning
claims, or configure the class to the name of a pool you prepared.

### The name `local-path`

The name is reused deliberately from `rancher/local-path-provisioner`, so
migrated PVCs keep resolving. Installing into a cluster that still has that
StorageClass **will fail**. To install alongside it, leave the class out:

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
storageClass:
  enabled: false
```
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# kustomization.yaml
patches:
  - target:
      kind: StorageClass
      name: local-path
    patch: |
      $patch: delete
      apiVersion: storage.k8s.io/v1
      kind: StorageClass
      metadata:
        name: local-path
```
{{< /tab >}}
{{< /tabs >}}

### Adding a class

To provision PVCs from a pool, create a class for it. For example,
this class uses an existing pool named `reserved`:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: local-path-reserved
provisioner: localvolume.k8s.maxf.dev
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
parameters:
  pool: reserved
```

Keep `volumeBindingMode: WaitForFirstConsumer`, so a volume is created on
the node its pod was scheduled to - otherwise you run the risk of creating unschedulable pods. `mountOptions` are
refused. Besides `pool`, the parameters are `overcommitPercent` and `inodeLimitPerGiB`, the
latter overriding the pool's inode ratio for this class.
