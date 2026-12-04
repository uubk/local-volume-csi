---
title: Configuration
weight: 2
---

## Configuration

The kustomize base includes the CRDs and the driver's default manifests.
Helm installs the CRDs only if you opt in. The two routes also differ in
how you change the driver configuration.

{{< tabs >}}
{{< tab name="Helm" >}}
Keep your values in a file and pass it on every upgrade so that supplying
new values does not accidentally reset earlier overrides. If you installed
with `crds.install=true`, that belongs in the file too.

```yaml
# values.yaml
controller:
  replicas: 3
```

```console
helm upgrade local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi \
  --version <version> --namespace kube-system -f values.yaml
```

The [Helm page](/docs/install/helm/#values) lists common settings. For the
complete list with defaults, run `helm show values oci://ghcr.io/uubk/charts/local-volume-csi`.
{{< /tab >}}
{{< tab name="kustomize" >}}
Add a patch to the [install overlay](/docs/install/kustomize/). Keep any
other resources, image overrides or patches you already use:

```yaml
# overlay/kustomization.yaml (excerpt)
patches:
  - target:
      kind: Deployment
      name: local-volume-csi-controller
    patch: |
      - op: replace
        path: /spec/replicas
        value: 3
```

```console
kubectl apply -k overlay
```
{{< /tab >}}
{{< /tabs >}}

Most settings are not on the driver but on a `LocalVolumePool`. The chart
can render one pool from its `pool.*` values when `pool.enabled=true`;
with kustomize you must the object yourself, no pool is created by default. Every field should be documented in the
[API reference](/docs/api/localvolumepool/).

- [Pools](pools/): creating one, limiting it to some nodes, several pools on
  one filesystem.
- [Storage classes](storage-classes/): the shipped `local-path` class and
  adding your own.
- [Pool policies](policies/): what happens when a pool fills up, when a node
  disappears, and to volumes local-path-provisioner left behind.
- [Webhook certificates](webhook-certificates/): rotation and cert-manager.
