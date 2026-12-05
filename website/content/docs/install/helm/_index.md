---
title: Helm
weight: 1
---

## Install the driver

Complete the [pre-install checks](/docs/install/#before-you-install) and pick a
version from the [releases](https://github.com/uubk/local-volume-csi/releases). Save the following as `values.yaml`. Keep StorageClass, node selector and
[image](/docs/install/#override-the-image-locations) overrides in this file
and pass it to both commands.

```yaml
crds:
  install: true
```

On a fresh cluster, install the driver **without a pool**. Helm resolves
resource kinds before it creates the CRDs, so it cannot create the first
`LocalVolumePool` in the same operation. `--wait` gives the admission
webhook time to become callable before the pool is submitted.

```console
helm install local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi \
  --version <version> --namespace kube-system --values values.yaml --wait
```

After [preparing the filesystem](/docs/configuration/pools/#prepare-the-filesystem)
on each selected node, add the following to `values.yaml`:

```yaml
pool:
  enabled: true
  path: /var/lib/local-volume/default
```

```console
helm upgrade local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi \
  --version <version> --namespace kube-system --values values.yaml --wait
```

[Verify the first volume](/docs/install/#verify-the-first-volume) before using
the class for workloads.

## CRD handling

**The CRDs are templates, gated by `crds.install`, which defaults to `false`.**
A default install therefore registers no CRDs and expects them to be there
already. If a cluster administrator or GitOps tool manages them, install
`config/crd/bases` from the same revision first, leave `crds.install: false`,
and keep that owner responsible for schema upgrades. Otherwise, on a new
installation set `crds.install: true` so Helm owns them. The chart templates
the CRDs because Helm [does not upgrade CRDs installed from a chart's `crds/` directory](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/#some-caveats-and-explanations).

> [!WARNING]
> **Keep `crds.install: true` in your values file on every upgrade if Helm owns the CRDs.**
> An upgrade that renders this value as `false` omits the CRDs. The keep
> annotation protects them from deletion, but Helm stops updating their schemas.

## Uninstalling

**Plan for the data before removing the driver.** (stating the obvious here, but please double-check).
Check `kubectl get localvolumes` and the PV reclaim policies. Do not delete a PVC just to make uninstall succeed:
with `Delete`, that can remove its data. Complete any intended volume cleanup while the controller and node agents are
still running.

When ready to uninstall, remove the driver's webhook configuration immediately
before the release. This removes the driver's admission checks; avoid concurrent
changes to pools and volumes. For the default helm release name:

```console
kubectl delete validatingwebhookconfiguration local-volume-csi --ignore-not-found
helm uninstall local-volume-csi --namespace kube-system
```

Without the first line, Helm removes the webhook's Service before the pool,
the pool delete is refused with `service "local-volume-csi-webhook" not
found`, and the release stays in `uninstalling`. If you have already hit
this, run `helm uninstall` a second time.

Helm keeps the CRDs. It removes a pool created by the release, but does not
remove separately managed pools or erase volume directories as an uninstall
step. Node taints and annotations can also outlive the release; see
[After `helm uninstall`](/docs/runbooks/exhaustion/#6-after-helm-uninstall).

> [!CAUTION]
> **Do not delete the CRDs while `kubectl get localvolumes` lists anything.**
> That deletes every `LocalVolume` without the webhook's in-use check, and the
> node agents then erase the data, including that of Bound volumes. If the
> agents are already gone, reinstalling the driver completes the deletion.

## Values

Run `helm show values oci://ghcr.io/uubk/charts/local-volume-csi` for the complete list. Common settings include:

| Key | Default | Notes |
|---|---|---|
| `crds.install` | `false` | Let Helm own the CRDs. See [CRD handling](#crd-handling). |
| `images.controller.repository`, `images.nodeAgent.repository` | `ghcr.io/uubk/local-volume-csi/controller`, `.../node-agent` | |
| `images.controller.tag`, `images.nodeAgent.tag` | `""` | Empty means the chart's `appVersion`. |
| `controller.replicas` | `2` | With the webhook enabled, losing all replicas blocks most requests to our CRs. |
| `controller.resources`, `controller.priorityClassName` | small requests, `system-cluster-critical` | |
| `controller.podSecurityContext`, `controller.securityContext` | the `restricted` Pod Security Standard | The second applies to the sidecars too. |
| `node.nodeSelector`, `node.affinity` | `{}` | Which nodes run an agent. See [Pools](/docs/configuration/pools/#clusters-where-only-some-nodes-host-volumes). |
| `node.tolerations` | the out-of-space taint, disk-pressure | You must at least keep the first: without it `NoExecute` evicts the agent itself, making recovery very hard. |
| `node.kubeletDir` | `/var/lib/kubelet` | Only for a non-default kubelet root directory. |
| `node.resyncPeriod`, `node.volumeResyncPeriod` | `""` (the agent's `60s`) | How often the agent re-reads pool capacity and each volume's usage. Usage figures and the exhaustion signals follow this cadence. |
| `controller.nodeStatusMaxAge` | `""` (the controller's `3m`) | A node whose status is older gets no new volumes. Keep it at three times `node.resyncPeriod` or more. |
| `pool.enabled` | `false` | Render a pool. See [Pools](/docs/configuration/pools/). |
| `pool.name`, `pool.path` | `default`, `/var/lib/local-volume` | |
| `pool.nodeSelector` | `{}` | Which nodes host the pool. |
| `pool.capacityBytes`, `pool.inodeLimitPerGiB` | `0` | `0` derives the value from the filesystem. |
| `pool.projectIDRange.start`, `.end` | `100000`, `199999` | |
| `pool.exhaustion.*`, `pool.orphanPolicy`, `pool.orphanGracePeriod`, `pool.legacyGCPolicy` | | See [Pool policies](/docs/configuration/policies/). |
| `storageClass.enabled` | `true` | See [Storage classes](/docs/configuration/storage-classes/). |
| `storageClass.name`, `storageClass.pool` | `local-path`, `default` | |
| `storageClass.reclaimPolicy`, `storageClass.isDefaultClass` | `Delete`, `false` | |
| `webhook.enabled` | `true` | `failurePolicy: Fail` is not a value. |
| `webhook.certManager.enabled` | `false` | See [Webhook certificates](/docs/configuration/webhook-certificates/). |
| `webhook.certManager.duration`, `.renewBefore` | `8760h`, `720h` | |
