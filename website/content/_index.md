---
title: local-volume-csi
---

## local-volume-csi

A Kubernetes CSI driver for local, node-attached storage. It turns `PersistentVolume` objects into
`LocalVolume` resources provisioned against a node's own disks, without a network
storage backend, and manages capacity, quota and cleanup on the node directly.

See the [documentation](/docs/) for [installation](/docs/install/), the
API reference and operational runbooks.
