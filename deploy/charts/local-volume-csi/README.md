# local-volume-csi

A CSI driver for node-local volumes backed by XFS project quotas.

See the [installation prerequisites](https://localvolume.k8s.maxf.dev/docs/install/) for storage-node preparation and the `local-path` StorageClass name. The chart requires Kubernetes 1.27 or newer. Nodes hosting a pool need Linux 5.14 or newer and an XFS filesystem with project quota accounting and enforcement enabled.

On a fresh cluster, install the driver first, wait for the controller to be ready, then enable the pool on upgrade. Keep `crds.install: true` in your values file for both steps and subsequent upgrades if Helm owns the CRDs. If another tool manages them, install the matching CRDs first and leave `crds.install: false`.

Follow the [Helm guide](https://localvolume.k8s.maxf.dev/docs/install/helm/) for the commands, image overrides, CRD ownership and uninstall precautions. The complete settings are in [values.yaml](values.yaml).
