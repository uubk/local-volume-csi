# Security policy

## Supported versions

Only the latest release receives security fixes. While the project is at 0.x,
fixes are not backported.

## Reporting a vulnerability

Please use [private vulnerability reporting](https://github.com/uubk/local-volume-csi/security/advisories/new),
not a public issue. Include the version, the Kubernetes and kernel versions,
and the steps to reproduce it.

This is a small project without an on-call rotation. Expect a first answer
within a week, on a best-effort basis. Fixes are published together with a
GitHub security advisory, which credits you unless you prefer otherwise.

## Scope

The node agent runs privileged, as root, on every storage node. These are
examples of what is in scope:

- A pod reads, changes or deletes data outside its own volume.
- A pod or the contents of a volume make the agent act on a path outside the pool.
- A user who can only create pods and PVCs gains further privileges, or gets
  around the limits an administrator set on a pool.
- A pod **in a user namespace** (`hostUsers: false`) escapes its quota.
- A published image, chart or binary does not match its signature or attestation.

Out of scope:

- Escaping a quota **without** a user namespace. The kernel allows it; see
  [Limitations](https://localvolume.k8s.maxf.dev/docs/architecture/limits/).
- Anything that needs write access to PersistentVolumes, `LocalVolume` or
  `LocalVolumePool` objects, or a privileged or `hostPath` pod. Whoever has
  that access is trusted like an administrator of the nodes.
