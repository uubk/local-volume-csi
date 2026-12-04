---
title: Suggested Runbooks
weight: 4
---

## Runbooks

Short procedures for the situations that need an admin.

- [Filesystem exhaustion](exhaustion/): a pool is full, pods get `ENOSPC`,
  the node may be tainted.
- [Retained volumes](retained-volumes/): a PVC was deleted under
  `reclaimPolicy: Retain`; this explains how to hand the data to a new claim, or how to reclaim the
  space.
- [Orphaned volumes](orphaned-volumes/): no Node carries the volume's
  identity. Decide whether to wait for its disk to return or release a deletion.
- [Migration from local-path-provisioner](migration/): adopt legacy volumes,
  turn on enforcement, swap the objects onto CSI, and collect what you are
  not migrating.
