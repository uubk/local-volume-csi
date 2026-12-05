# local-volume-csi

A CSI driver for node-local K8S persistent volumes with enforced size limits.

> **Status: alpha.** Expect breaking changes - though I know that you use this to manage data so there should always be
> migrations

## Why do I need this?

If you run small Kubernetes clusters, you've probably run into this issue: There is no cloud controller that
conveniently attaches disks to your nodes, but you still need to store your data somewhere. Rook (CEPH) is an option,
but for small clusters that is a bit too heavy.
Alternatively, even in larger clusters, sometimes you need high-IOPS storage on local NVMe SSDs.
In those cases, you'd normally use a node-local provisioner such as `local-path-provisioner`. 
That works in that it allocates storage, but most unfortunately, it never enforces any kind of quota, so the first
misbehaving service will cause an outage.

local-volume-csi instead handles it differently: This project uses XFS project quotas to limit each PV to actually
consume at most its size and a pool to allocate at most its capacity to PVs (with optional overcommit being available for
dev environments). Because it runs as a CSI plugin, consumed and available space is also properly reported to kubelet
which both fixes your monitoring and fixes allocation issues you might have experienced with `local-path-provisioner`.
Furthermore, it has configurable exhaustion handling - you get to choose if, when and how workloads are evicted when
your disk fills up.

Finally, on the off chance that you have already set up the `local-path-provisioner` on a dedicated XFS volume, there
is an [in-place migration](https://localvolume.k8s.maxf.dev/docs/runbooks/migration/) - which has some extra requirements,
but `lv-preflight adoptable` can check this for you.

Note: All data stays local on a node (as the name implies) - that means volumes are fixed in place and cannot be moved
to a different node after creation.

## Does it work for you?

You need Kubernetes 1.27 or newer, and storage nodes running Linux 5.14 or
newer with an XFS filesystem mounted with `prjquota`.

To check a cluster, download `lv-preflight` from the
[releases](https://github.com/uubk/local-volume-csi/releases) and run:

```console
lv-preflight check --pool-path /var/lib/local-volume/default
```

It reports each node's kernel and quota state, suggests a pool directory with
the command to prepare it, and exits non-zero if something blocks installation.
See the [install guide](https://localvolume.k8s.maxf.dev/docs/install/#before-you-install)
for the full list of requirements.

## Install

[Prepare the pool directory](https://localvolume.k8s.maxf.dev/docs/configuration/pools/#prepare-the-directory)
on each storage node, then install the driver and add the pool once it is ready:

```console
helm install local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi -n kube-system --set crds.install=true --wait
helm upgrade local-volume-csi oci://ghcr.io/uubk/charts/local-volume-csi -n kube-system --reuse-values --set pool.enabled=true,pool.path=/var/lib/local-volume/default --wait
```

The chart ships a StorageClass named `local-path`; if one already exists,
[rename or omit it](https://localvolume.k8s.maxf.dev/docs/configuration/storage-classes/).
For pinned versions, values files, kustomize and verifying the first volume,
see the full [install guide](https://localvolume.k8s.maxf.dev/docs/install/).

## Documentation

The architecture, API reference and runbooks are at
https://localvolume.k8s.maxf.dev/docs/.

## Hacking

The repository layout, the `make` targets and what local development needs are
in [HACKING.md](HACKING.md).

## Licence

[Apache-2.0](LICENSE).
