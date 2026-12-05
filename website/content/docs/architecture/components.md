---
title: Components
weight: 1
---

## Components

Two binaries, three upstream sidecars, one admission webhook and one
operator CLI. The chart installs the cluster components, not the CLI; the
names below are the chart's defaults.

### Controller: Deployment `local-volume-csi-controller`

By default we deploy two replicas with leader election. Reconcilers run on the leader only; the
CSI socket and the admission webhook are served by every replica. Each pod
contains the controller and the two upstream sidecars that reach it over a Unix
socket inside the pod.

| Container | Role |
|---|---|
| `controller` | CSI Identity and Controller services; every reconciler below; the admission webhook; `/metrics` on port 8080; `/healthz` and `/readyz` on 8081. |
| `csi-provisioner` (external-provisioner) | Watches PVCs. Calls `CreateVolume` and `DeleteVolume`, creates and deletes PVs. Polls `GetCapacity` and publishes `CSIStorageCapacity` objects for the scheduler. |
| `csi-resizer` (external-resizer) | Watches PVC size increases and calls `ControllerExpandVolume`. |

What the controller container does, by code path:

| Part | Code | Runs when | Does |
|---|---|---|---|
| CSI Controller service | `internal/controller/csi` | a sidecar calls it | `CreateVolume`: StorageClass to pool, checks the chosen node's `LocalVolumeNode` has room, creates the `LocalVolume`, waits for phase `Ready`. `DeleteVolume`: deletes the `LocalVolume`, waits for it to be gone. `ControllerExpandVolume`: checks room for the delta, patches `spec.requestedBytes`. `GetCapacity`: reads `LocalVolumeNode.status`. |
| Adoption | `internal/controller/adoption` | a PV carries `localvolume.k8s.maxf.dev/adopt` | Creates a `LocalVolume` (`Adopted`, `Account`) that points at the legacy PV's existing directory. |
| GrowToActual | `internal/controller/grow` | a `LocalVolume` carries `enforcement=GrowToActual` | Raises the PVC request and `spec.requestedBytes` to cover what is already on disk. |
| Enforcement guard | `internal/controller/webhook` | `LocalVolume` CREATE or UPDATE | Refuses moving an adopted volume to `Enforce` while its usage is over the limit or its walk is unfinished. `failurePolicy: Ignore`. |
| Delete guard | `internal/controller/webhook` | `LocalVolume` DELETE; `LocalVolumePool` CREATE, UPDATE, DELETE | Refuses deleting a `LocalVolume` whose PV is `Bound`, `Available` or `Pending` with a claim, or whose swap is in flight. Refuses nested pool paths and deleting a pool that still has volumes. `failurePolicy: Fail`. |
| caBundle reconciler | `internal/controller/webhook` | the `ValidatingWebhookConfiguration` changes | Keeps the self-signed CA in the webhook configuration. Not used with cert-manager. |
| Legacy GC | `internal/controller/legacygc` | a `rancher.io/local-path` PV goes `Released` | Under `legacyGCPolicy: Delete`, creates a cleanup `LocalVolume` so the node agent removes the directory, then deletes the PV. |
| Swap | `internal/controller/swap` | a PV carries `localvolume.k8s.maxf.dev/swap` | Replaces a legacy PV and PVC with this driver's CSI objects, keeping the data in place. |
| Retained | `internal/controller/retained` | a PV changes phase | Sets `status.retainedAt` when a PV is `Released` with nothing coming to delete it, clears it on rebind, and keeps `spec.claim` current. |
| Orphan reaper | `internal/controller/reaper` | a Node or `LocalVolumePool` changes | Marks phase `Orphaned` when no Node carries a volume's identity. Under `orphanPolicy: Delete`, releases already-requested deletions after the grace period. |
| Exhaustion | `internal/controller/exhaustion` | node or pool state changes, or a volume is created or deleted | Emits per-volume events on PVCs and per-pool events on Nodes, manages the out-of-space taint, and annotates nodes hosting volumes to prevent autoscaler scale-down. |
| Metrics | `internal/controller/metrics`, `legacygc`, `swap` | Prometheus scrapes | Computes every `localvolume_*` series from the informer caches. Both replicas serve identical values; aggregate with `max()`. |

Reconcilers read `LocalVolume`, `LocalVolumePool`, `LocalVolumeNode`,
`PersistentVolume` and `Node` from shared informer caches. PVCs are read
directly from the API server when needed.

### Node agent: DaemonSet `local-volume-csi-node`

One privileged pod per node, priority `system-node-critical`, tolerating its
own out-of-space taint and kubelet's disk-pressure taint. It mounts the
kubelet directory and the host's root filesystem at `/host`, with mount
propagation from the host, and resolves every pool and volume path from the
API under that root (`--host-root`). No pool path has to be configured on the
DaemonSet, and a filesystem mounted on the node after the agent started is
visible to it. The API, the `.meta` descriptors and `/etc/projects` all keep
the host path; only the calls into the kernel are prefixed.

| Container | Role |
|---|---|
| `node-agent` | CSI Identity and Node services on the kubelet plugin socket; the two reconcilers below; `/healthz` and `/readyz` on 8081. An unusable pool fails the agent's readiness probe, not its liveness probe. |
| `csi-node-driver-registrar` | Tells kubelet where the socket is. |

| Part | Code | Runs when | Does |
|---|---|---|---|
| Node reconciler | `internal/node/agent` (`reconciler.go`, `pools.go`, `capacity.go`) | every 60 s | Resolves which pools select this node and the node's identity. Checks each pool root: XFS, project quota accounting and enforcement on, directory exists, mode `0700 root:root`. Creates a missing root once per node, when its parent is a quota-enabled XFS mount point, and records it in `status.poolRoots`. Runs `statfs`, sums the node's volumes, writes `LocalVolumeNode.status` and its conditions. |
| Volume reconciler | `internal/node/agent` (`volume_reconciler.go`, `provision.go`, `release.go`) | a `LocalVolume` with `spec.nodeID` equal to this node is created, deleted or changed by someone else, and every 60 s | Provisioning: allocates a project ID that no `LocalVolume` and no file on the filesystem holds, creates the directory, stamps the project ID, applies limits per `quotaMode`, walks adopted trees in time-boxed slices, reads usage, writes `status` and the `exceeds-request` label. Release: on deletion, removes the directory (unless it carries another volume's project ID) and clears the project's limits, then removes the `node-cleanup` finalizer. |
| Quota engine | `internal/linux/quota` | called by the reconcilers | The syscalls: `FS_IOC_FSSETXATTR` to stamp a project ID, `quotactl_fd` to set and read limits, `statfs` for capacity. |
| Volume filesystem | `internal/node/volumefs` | called by the reconcilers | Directory create and remove with modes, the `.meta` descriptor file, the `/etc/projects` and `/etc/projid` projection. |
| CSI Node service | `internal/node/csi` | kubelet calls it | `NodePublishVolume`: bind-mounts the directory into the pod, applying the pod's fsGroup as `2770` plus setgid. `NodeUnpublishVolume`: unmounts and `rmdir`. `NodeGetVolumeStats`: usage from `quotactl`. `NodeExpandVolume`: waits for the agent to apply the new limit. `NodeGetInfo`: topology segment and the volume cap. |

### Admission webhook

Served by the controller pods through the Service `local-volume-csi-webhook`
and registered as `ValidatingWebhookConfiguration local-volume-csi` with
three entries:

| Entry | Operations | Failure policy | Guards |
|---|---|---|---|
| `localvolumes.localvolume.k8s.maxf.dev` | `LocalVolume` DELETE | `Fail` | Deleting a volume whose data is still referenced. |
| `localvolumes-adoption.localvolume.k8s.maxf.dev` | `LocalVolume` CREATE, UPDATE | `Ignore` | Unsafe `Account` to `Enforce` transitions on adopted volumes. |
| `localvolumepools.localvolume.k8s.maxf.dev` | `LocalVolumePool` CREATE, UPDATE, DELETE | `Fail` | Nested pool paths; deleting a pool with volumes. |

The certificate is self-signed by the controller and stored in the Secret
`local-volume-csi-webhook-cert`, or issued by cert-manager when
`webhook.certManager.enabled` is set. With `failurePolicy: Fail`, a
webhook outage blocks `LocalVolume` deletion and `LocalVolumePool` creation,
update and deletion. `LocalVolume` creation and update fail open if the
webhook is unreachable. As a last resort, deleting the configuration disables
all three guards; reapply it or run `helm upgrade` to restore them.

### Operator CLI: `lv-preflight`

Download it from the [release page](https://github.com/uubk/local-volume-csi/releases) and run it from your own machine against your kubeconfig.
It can run a pod on each node to figure out if the node is suitable for local path CSI (`check`) - this uses the same
mechanism as `kubectl debug` and deletes the pod immediately after execution.

| Subcommand | Answers |
|---|---|
| `check` | Before installing: does the cluster meet the [prerequisites](/docs/install/#quick-check), and which filesystems on each node could back a pool. |
| `adoptable` | For every legacy hostPath or local PV: would adoption be accepted, and why not. |
| `status` | For every adopted volume: live usage and the verdict an `Enforce` transition would get now. |
| `consumers` | Every volume ranked by size per node and pool, retained volumes first. |

### Ports and endpoints

| Component | Endpoint | Purpose |
|---|---|---|
| controller | `:8080/metrics` | Prometheus. Both replicas export the same series; aggregate with `max()`. |
| controller | `:8081/healthz`, `/readyz` | Liveness; readiness is "caches synced, the webhook certificate valid, and the webhook configuration's caBundle trusts it" — so a replica the apiserver cannot call is not in the Service's endpoints. |
| controller | `:9443` | Webhook TLS. The Service publishes it as 443. |
| controller | `unix:///csi/csi.sock` | CSI, reachable only by the sidecars in the pod. |
| node-agent | `:8080/metrics` | controller-runtime metrics only; no `localvolume_*` series. |
| node-agent | `:8081/healthz`, `/readyz` | Readiness fails while any pool on the node is unusable. |
| node-agent | `/var/lib/kubelet/plugins/localvolume.k8s.maxf.dev/csi.sock` | CSI, reachable only by kubelet. |
