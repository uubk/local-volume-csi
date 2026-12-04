---
title: Limitations
weight: 5
---

## Limitations

This is a list of things that the driver either doesn't do or only does partially. This is partially intentional and
partially a result of limited time:

- **Node-local only.** A volume exists on one node. Losing its disk means
  losing its data unless you have a backup. No replication, snapshot, clone
  or block mode is offered. Access modes
  are `ReadWriteOnce` and `ReadWriteOncePod`; volume mode is `Filesystem`.
- **XFS with project quotas only.** Kernel 5.14 or newer (for `quotactl_fd`),
  the pool on XFS mounted with `prjquota`, Kubernetes 1.27 or newer. Anything
  else makes the node refuse to serve rather than serve unenforced.
- **Quotas do not contain a hostile workload.** Linux lets the owner of a file
  change its XFS project ID. Any process in a pod, even non-root and without
  capabilities, can move its files out of the quota or charge them to another
  volume. The kernel refuses this inside a user namespace, so set
  `hostUsers: false` on pods you do not trust (enabled by default since
  Kubernetes 1.33).
- **Capacity-aware scheduling is best-effort.** The scheduler compares one
  PVC at a time against `CSIStorageCapacity`, which refreshes about once a
  minute. Two volumes can pass the check against the same free space; the
  controller then returns `ResourceExhausted` and the scheduler retries
  elsewhere. A pod with several PVCs can be placed where the first fits and
  the second does not, and only manual intervention recovers it. Prefer one
  PVC per pod, or size a pod's total well under a node's capacity.
- **Pools sharing a filesystem are accounted independently.** A pool with no
  `capacityBytes` derives its limit from the whole disk and knows nothing of a
  sibling pool's bookings, so two of them can together book twice what exists.
  Set `capacityBytes` on every pool that shares a filesystem; see
  [Several pools on one filesystem](/docs/configuration/pools/#several-pools-on-one-filesystem).
- **No per-claim capacity reservation.** Capacity is held per pool and
  reached through a StorageClass, so capped sibling pools are the way to keep
  room for one workload.
- **`StorageClass.mountOptions` are refused**, not silently dropped. A PV
  carrying mount options fails `NodePublishVolume` with `InvalidArgument`.
- **A pool that fills cannot be recovered automatically.** The driver reports,
  optionally taints, and names the consumers. Deciding what to delete something an admin has to do.
  Evicted pods do not move to other nodes, because their PVCs are
  pinned to this one.
- **A pool on the root filesystem interacts with kubelet's own eviction.**
  kubelet can evict pods under `nodefs` pressure, but eviction does not
  reclaim their PV data. `Evicted` pods can hold `pvc-protection`. Put the pool on a
  filesystem that is not the root one.
- **Byte overcommit does not reduce a volume's inode limit.** The sum of
  inode limits can exceed what the filesystem can hold (`inodesMax`); the
  driver warns rather than refusing the allocation. Larger XFS filesystems
  can have a lower derived inodes-per-GiB ratio because `mkfs.xfs` uses
  a lower default `imaxpct`. File-dense workloads may need an explicit
  `inodeLimitPerGiB`.
- **`maxVolumesPerNode` is advertised at CSI registration.** If you change
  it, restart the node agent and check the allocatable count on `CSINode`.
- **The webhook is co-located with the controller.** If no webhook replica
  is reachable, the API server blocks `LocalVolume` deletion and
  `LocalVolumePool` creation, update and deletion. The admission check on
  `LocalVolume` creation and update fails open.
- **Adoption needs the legacy directory on a quota-capable XFS filesystem.**
  A stock local-path-provisioner install writes to `/opt/local-path-provisioner`
  on the root filesystem, usually ext4; those volumes can only be copied, not
  adopted.
- **`helm uninstall` leaves state behind on purpose.** Helm-managed CRDs
  are kept (`helm.sh/resource-policy: keep`); uninstall is not a volume
  cleanup procedure. A chart-managed pool is not itself marked to keep. A standing out-of-space
  taint or scale-down annotation remains on the Node until removed by hand.
- **No `ServiceMonitor` or Prometheus rules are shipped.**
- **SELinux is untested.** Support is claimed in neither direction.
- **One volume reconcile at a time per agent.** New volumes can queue
  behind other provisioning requests or a slice of an adoption walk.
- **Orphaned directories are not recovered.** A directory whose
  `LocalVolume` was lost is reported nowhere today; the `.meta` descriptor is
  what a future scan would read.
