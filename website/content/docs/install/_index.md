---
title: Installing
weight: 1
---

local-volume-csi provisions directories on a node's XFS filesystem and uses
project quotas to limit each volume's space and inode usage. Volumes stay on
the node that holds their data; the driver does not replicate them.

## Before you install

- **Cluster:** Kubernetes 1.27 or newer. Cluster policy must allow the privileged node agent and its host mounts. The admission webhook uses a self-signed certificate by default; [cert-manager is optional](/docs/configuration/webhook-certificates/).
- **Storage nodes:** Linux 5.14 or newer with XFS project quota support (`CONFIG_XFS_QUOTA`). [Mount an XFS filesystem with `prjquota`](/docs/configuration/pools/#prepare-the-filesystem); both accounting and enforcement must be active. The agent creates the pool directory under the mount point. If a selected node fails these checks, its agent stays running but reports `Ready=False` on the **LocalVolumeNode**, not the Kubernetes Node (so that nobody panics since many tools scrape the node state). If only some nodes host storage, [set the pool selector](/docs/configuration/pools/#clusters-where-only-some-nodes-host-volumes).
- **StorageClass:** Check `kubectl get storageclass` before installing. Both install routes ship a class named `local-path` by default. If another provisioner already owns it, [omit or rename the driver's class](/docs/configuration/storage-classes/) rather than replacing the existing one.

The driver does not translate UIDs or GIDs between containers, and it does not manage SELinux labels. Quotas limit usage; they do not replace file permissions, host access controls, or backups. See [Limits](/docs/architecture/limits/).

### Quick check

The above things can also be checked with `lv-preflight` - download it from the [release page](https://github.com/uubk/local-volume-csi/releases) and run it against
the cluster:

```console
lv-preflight check --pool-path /var/lib/local-volume/default
```

Adjust `--namespace`, `--node-selector` and `--pool-path` if required.
Each node reports its kernel, each disk filesystem's quota state and a suggested pool directory with a command that
would prepare it. The command exits non-zero when something blocks installation.

You need permission to create, get and delete pods and read pod logs in that namespace. Rejected
pods and images that fail to pull are reported, since the agent would hit the same problem.
`--skip-probe` runs only the API checks. If your nodes pull from a private registry, pass that copy
of the node-agent image with `--image`.

### Verify the signatures

The release workflow signs the images and the Helm chart with
[cosign](https://docs.sigstore.dev/cosign/system_config/installation/), without a
long-lived key. To check that they come from this repository, use cosign 3 or newer:

```console
VERSION=<version>
for artifact in local-volume-csi/controller local-volume-csi/node-agent charts/local-volume-csi; do
  cosign verify "ghcr.io/uubk/$artifact:$VERSION" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity "https://github.com/uubk/local-volume-csi/.github/workflows/release.yml@refs/tags/v$VERSION"
done
```

The `lv-preflight` archives carry a build attestation instead:

```console
gh attestation verify lv-preflight_*.tar.gz --repo uubk/local-volume-csi
```

### Make the images available

If you cannot pull images from public repositories, you have several alternative options.

#### Build from source

`make images` builds tarballs for Linux for the architecture of the host where you run it. They end up in `bin/images`.
You can also use `IMAGE_PLATFORM` for a different target  (for example, `make images IMAGE_PLATFORM=linux/amd64`).
Use
```console
sudo k3s ctr images import controller.tar
sudo k3s ctr images import node-agent.tar
```
to import them straight into a node (very useful for testing), or push them to a registry your cluster can access.

#### Copy

If you can't pull from public repositories, the author assumes that you have an internal repository that you can pull
from. In addition to the two images of the project (controller and node-agent), you will also need to copy the three
standard CSI images (csi-provisioner, csi-resizer and csi-node-driver-registrar).
 
#### Override the image locations

No matter whether you copy the images or build them, you'll need to tell Helm or Kustomize where they are located.

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
# values.yaml
images:
  controller:
    repository: registry.example.com/local-volume-csi/controller
  nodeAgent:
    repository: registry.example.com/local-volume-csi/node-agent
sidecars:
  provisioner:
    repository: registry.example.com/sig-storage/csi-provisioner
  resizer:
    repository: registry.example.com/sig-storage/csi-resizer
  nodeDriverRegistrar:
    repository: registry.example.com/sig-storage/csi-node-driver-registrar
```

Each entry also takes a `tag`. Without one, the driver images use the chart's
`appVersion`.
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# overlay/kustomization.yaml (excerpt)
images:
  - name: ghcr.io/uubk/local-volume-csi/controller
    newName: registry.example.com/local-volume-csi/controller
  - name: ghcr.io/uubk/local-volume-csi/node-agent
    newName: registry.example.com/local-volume-csi/node-agent
  - name: registry.k8s.io/sig-storage/csi-provisioner
    newName: registry.example.com/sig-storage/csi-provisioner
  - name: registry.k8s.io/sig-storage/csi-resizer
    newName: registry.example.com/sig-storage/csi-resizer
  - name: registry.k8s.io/sig-storage/csi-node-driver-registrar
    newName: registry.example.com/sig-storage/csi-node-driver-registrar
```

Each entry also takes a `newTag`. Without one, the base's tag is kept.
{{< /tab >}}
{{< /tabs >}}

## Choosing how to install

This project publishes both Helm and Kustomize. Both routes install the same driver and are equally supported; the
kustomize base contains the default chart workloads plus the CRDs.

The author recommends you to use whichever of the two you are more familiar with. 

{{< cards cols="2" >}}
  {{< card link="helm/" title="Helm" subtitle="Values, in-place upgrades, and optionally Helm-owned CRDs." >}}
  {{< card link="kustomize/" title="kustomize" subtitle="Plain manifests for `kubectl apply -k`, CRDs included. Patch whatever you need." >}}
{{< /cards >}}

## Verify the first volume

After creating the pool, check `kubectl get localvolumenodes`. On a node
selected by the pool, expect `STATUS=True`, at least one pool, and nonzero
capacity. A node selected by no pool can be ready with zero capacity.

Run `kubectl get storageclass local-path` and check that `PROVISIONER` is
`localvolume.k8s.maxf.dev`. If you kept a legacy `local-path` class, use a
separate class for this driver and substitute its name below; otherwise the
test would exercise the wrong provisioner. With `WaitForFirstConsumer`, a
claim **without a Pod** normally stays `Pending`.

Save the following as `smoke.yaml`. Run all the commands below in the same
empty test namespace.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: local-volume-smoke
spec:
  storageClassName: local-path
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: local-volume-smoke
spec:
  restartPolicy: Never
  containers:
    - name: check
      image: busybox:1.36
      command: [sh, -ec, 'echo mounted > /data/check && cat /data/check']
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: local-volume-smoke
```

```console
kubectl apply -f smoke.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/local-volume-smoke --timeout=3m
kubectl logs local-volume-smoke
kubectl get pvc local-volume-smoke
```

Expect `mounted` in the log and `Bound` on the claim. If the Pod does not
finish, describe both the Pod and PVC to see the error message.
Remove **only the test resources**, Pod first. With the default `Delete`
reclaim policy, deleting the PVC also removes its volume and data.

```console
kubectl delete pod local-volume-smoke
kubectl delete pvc local-volume-smoke
```
