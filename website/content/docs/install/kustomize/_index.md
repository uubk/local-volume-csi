---
title: kustomize
weight: 2
---

## Install the driver

The generated `deploy/kustomize/base` includes the CRDs and driver, but no
pool. From the repository root, create `overlay/kustomization.yaml` with the
following contents. Complete the [pre-install checks](/docs/install/#before-you-install)
and add any StorageClass, node selector or
[image](/docs/install/#override-the-image-locations) overrides before applying.

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../deploy/kustomize/base
```

```console
kubectl apply -k overlay
kubectl -n kube-system rollout status deployment/local-volume-csi-controller
kubectl -n kube-system rollout status daemonset/local-volume-csi-node
```

The workloads run in `kube-system`; CRDs and the StorageClass are
cluster-scoped. Once the controller is Ready, [prepare and create the pool](/docs/configuration/pools/)
in a second apply, then [verify the first volume](/docs/install/#verify-the-first-volume).

To upgrade, move the base to the new release and apply again. The base names
the images of its own release; if you override their tags, update those too.

To use the base remotely, list its files by raw URL pinned to a release tag
(`<tag>`, such as `v0.1.0`). A `//deploy/kustomize/base?ref=` Git base does not
work: the repository uses SHA-256 Git objects (which the author thought might be a good idea to test),
which kustomize cannot fetch.

```yaml
resources:
  - https://raw.githubusercontent.com/uubk/local-volume-csi/<tag>/deploy/kustomize/base/crds/localvolume.k8s.maxf.dev_localvolumenodes.yaml
  - https://raw.githubusercontent.com/uubk/local-volume-csi/<tag>/deploy/kustomize/base/crds/localvolume.k8s.maxf.dev_localvolumepools.yaml
  - https://raw.githubusercontent.com/uubk/local-volume-csi/<tag>/deploy/kustomize/base/crds/localvolume.k8s.maxf.dev_localvolumes.yaml
  - https://raw.githubusercontent.com/uubk/local-volume-csi/<tag>/deploy/kustomize/base/resources.yaml
```

### Splitting out CRDs

If another tool manages the CRDs, have it install the matching schemas
first. Omit the CRDs from your overlay with this patch:

```yaml
patches:
  - target:
      kind: CustomResourceDefinition
    patch: |
      $patch: delete
      apiVersion: apiextensions.k8s.io/v1
      kind: CustomResourceDefinition
      metadata:
        name: ignored
```

## Uninstalling

> [!CAUTION]
> **Do not run `kubectl delete -k` on an overlay that still includes the CRDs.**
> Deleting them deletes every `LocalVolume` without the webhook's in-use check,
> and the node agents then erase the data, including that of Bound volumes. If
> the agents are already gone, reinstalling the driver completes the deletion.

Stop the Pods that use the volumes and complete any intended volume cleanup
while the driver is still running. Then add the [patch that omits the CRDs](#splitting-out-crds)
to your overlay and check that this prints nothing:

```console
kubectl kustomize overlay | grep 'kind: CustomResourceDefinition'
```

Remove the webhook configuration first so that it cannot refuse the deletion
of a pool in your overlay:

```console
kubectl delete validatingwebhookconfiguration local-volume-csi --ignore-not-found
kubectl delete -k overlay --ignore-not-found
```

Delete the CRDs only once `kubectl get localvolumes` is empty. Node taints and
annotations can outlive the driver; see
[After `helm uninstall`](/docs/runbooks/exhaustion/#6-after-helm-uninstall),
which applies here too.
