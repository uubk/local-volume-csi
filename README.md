# local-volume-csi

A CSI driver for node-local volumes backed by XFS project quotas.
It can [adopt eligible local-path-provisioner volumes](https://localvolume.k8s.maxf.dev/docs/runbooks/migration/) without copying their data.

> **Status: alpha.** The API group is `v1alpha1`. Expect breaking changes.

Documentation, including the architecture, the API reference and the
operator runbooks, is at https://localvolume.k8s.maxf.dev/docs/.

## Prerequisites

- Kubernetes 1.27 or newer.
- On storage nodes: Linux 5.14 or newer (`quotactl_fd`), XFS project quota support, and an XFS filesystem mounted with `prjquota`. Prefer a dedicated filesystem; see [Exhaustion handling](#exhaustion-handling).

## Features
- Per-volume byte and inode usage reported to kubelet
- Byte and inode quota enforcement, with configurable overcommit for bytes only
- Capacity-aware scheduling
- Optional node taints when pool usage crosses a threshold

## Exhaustion handling
Evicting a Pod does not free the data in its persistent volume. If a pool
fills, the driver reports the condition and can taint the node to stop new
Pods (`NoSchedule`) or evict Pods that do not tolerate the taint (`NoExecute`).
Neither action reclaims space. See the [exhaustion runbook](https://localvolume.k8s.maxf.dev/docs/runbooks/exhaustion/) for recovery.

## Custom resources

| Kind | Purpose |
|---|---|
| `LocalVolume` | One provisioned volume: its pool, node, size and lifecycle phase. The thing behind every PV. |
| `LocalVolumePool` | A directory on an XFS filesystem that volumes are carved out of |
| `LocalVolumeNode` | Per-node state: the pools it hosts, its capacity, and its conditions. |

All three are in the group `localvolume.k8s.maxf.dev` (and as a neat little trick, `https://localvolume.k8s.maxf.dev/<Resource name>` is a valid URL that points you towards its doc)

## Installing

Start with the [install guide](https://localvolume.k8s.maxf.dev/docs/install/)
to prepare storage nodes and check for an existing `local-path` StorageClass.
Install using [Helm](https://localvolume.k8s.maxf.dev/docs/install/helm/) or
[kustomize](https://localvolume.k8s.maxf.dev/docs/install/kustomize/).
Create the first pool after the controller is ready, then use the guide's
disposable PVC and Pod to verify a write through the mount.

## Hacking

The repository layout, the `make` targets and what local development needs are
in [HACKING.md](HACKING.md).

## Licence

[Apache-2.0](LICENSE).
