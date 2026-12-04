---
title: Architecture
weight: 3
---

## Architecture

local-volume-csi turns directories on a node's XFS filesystem into
PersistentVolumes with real size limits, enforced by XFS project quotas.
There is no network storage: a volume lives on exactly one node, and the pod
that uses it is scheduled onto that node.

This section exists so you can find your way around when something
misbehaves. It lists the components, shows how a request moves through them and
indicates which object or log to look at for each kind of problem.

- [Components](components/): what runs where, and what each piece is
  responsible for.
- [Data flows](data-flows/): provisioning, mounting, expansion, deletion,
  capacity, exhaustion and migration, as sequence diagrams.
- [Objects and state](objects/): the three custom resources, who writes
  which field, phases, conditions, labels, events, metrics, and what is on
  disk.
- [Limits](limits/): what the driver does not do.

### The system in one picture

```mermaid
flowchart LR
  subgraph cp["Control plane: Deployment local-volume-csi-controller, 2 replicas"]
    prov["external-provisioner"]
    res["external-resizer"]
    ctl["controller<br/>CSI Controller service<br/>reconcilers, webhook, metrics"]
  end
  subgraph nd["Each storage node: DaemonSet local-volume-csi-node"]
    reg["node-driver-registrar"]
    agent["node-agent<br/>CSI Node service<br/>quota engine, capacity"]
    pool[("XFS pool<br/>/var/lib/local-volume")]
  end
  api[("Kubernetes API<br/>LocalVolumePool, LocalVolume, LocalVolumeNode<br/>PV, PVC, Node, Events")]
  kubelet["kubelet"]
  sched["scheduler"]

  prov -- "gRPC" --> ctl
  res -- "gRPC" --> ctl
  ctl <--> api
  agent <--> api
  reg -. "registers socket" .-> kubelet
  kubelet -- "gRPC" --> agent
  agent -- "mkdir, ioctl, quotactl, statfs" --> pool
  sched -- "CSIStorageCapacity, PV nodeAffinity" --> api
```

Two rules hold everywhere:

- **The controller decides, the node agent touches the disk.** Only the
  node agent ever creates, stamps, mounts or removes a directory. Only the
  controller ever writes a Node object (the out-of-space taint and the
  scale-down annotation).
- **The `LocalVolume` object is the API between them.** The controller
  writes what it wants into `spec`; the agent on the named node does it and
  reports in `status`. Provisioning waits for `Ready`, and deletion waits
  for cleanup. Kubelet sends mount and unmount requests directly to the
  node agent. No direct RPCs are done between the controller and the agent.

### Objects at a glance

| Object | Written by | Purpose |
|---|---|---|
| `LocalVolumePool` | Administrator| A pool root path, the nodes hosting it, and all policy properties. |
| `LocalVolume` | Controller and node agent | One volume, named like the PV it backs. Its spec describes the desired volume; its status records usage, phase and lifecycle marks. |
| `LocalVolumeNode` | node agent | One node's capacity and health, with one entry per pool. Named like the Node. |
| `StorageClass` | Administrator | Maps to one pool through `parameters.pool`. Always `WaitForFirstConsumer`. |
| `PersistentVolume`, `PersistentVolumeClaim` | external-provisioner, kube-controller-manager | Standard. The PV's `nodeAffinity` is what pins pods to the node from a scheduler perspective. |
| `CSIStorageCapacity` | external-provisioner | Free space per node and StorageClass, from `GetCapacity`. The scheduler reads it. |
| Node taints and annotations | controller | `localvolume.k8s.maxf.dev/out-of-space`; `cluster-autoscaler.kubernetes.io/scale-down-disabled`. |

All three custom resources are cluster-scoped. Short names: `lv`, `lvpool`, `lvnode`.
