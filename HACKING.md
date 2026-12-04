# Hacking on local-volume-csi

What to install, where things live, and what `make` will do for you. Users want
[README.md](README.md); operators installing the driver want the
[chart README](deploy/charts/local-volume-csi/README.md).

## What you need

**Go**, at the version `go.mod` pins, and nothing else at all for `make test`
and `make lint`. The build, test and lint tools are `go tool`
dependencies pinned in `go.mod` — controller-gen, golangci-lint, helm, ko,
actionlint, setup-envtest and crd-ref-docs — so each builds from the module
cache the first time it is used, at the version CI uses, and a separately
installed copy cannot drift from it. `make lint` does build golangci-lint into
`bin/` rather than running it through `go tool`, because it has to run for the
host GOOS while type-checking `GOOS=linux`; that is automatic.

**For the envtest suites** — `make test-api`, and the envtest-gated cases
throughout `internal/` — nothing, in advance: the target sets
`KUBEBUILDER_ASSETS` itself, and setup-envtest fetches the apiserver and etcd
binaries into `bin/` on first use. `make envtest` is that same fetch on its
own, which is what you want to prime the cache or to hand the path to an IDE.
Worth knowing either way: those cases SKIP rather than fail when the assets are
absent, so `make test` can look green having run almost none of them.

**For the kernel-facing tests** — `make test-integration` — a Linux kernel 5.14
or newer (for `quotactl_fd`), root, and `xfsprogs`. The quota engine makes real
`quotactl` and `ioctl` calls against a real XFS filesystem that the suite builds
itself on a loopback device; there is no emulation underneath it, which is the point.
On macOS that means a VM: `make dev-vm` creates and starts it, `make dev-vm-test`
runs the suite inside it. See [hack/README.md](hack/README.md).

**For the e2e suite** — `make test-e2e` — the k3s Lima VM from `make e2e-vm`,
with `limactl` and `kubectl` on PATH. `make e2e-deploy` builds both images with
ko, imports them into the VM's containerd and installs or upgrades the chart,
including its Helm-owned CRDs; it does **not** start the VM, so a stopped VM fails there rather than
during creation. The k3s VM asks for 4 CPUs and 6 GiB (`hack/lima-k3s.yaml`)
on top of whatever the development VM is holding, so unless the host has room
for both, `limactl stop local-volume-dev` first. `make e2e-down` stops the k3s
VM when you are done with it.

**Nothing in the test suites needs a cloud account, a registry login or a
network path to GHCR.** `make images` builds both images with ko straight to
local tarballs (`--push=false`), `make e2e-load` imports those into the VM's
containerd, and `test/e2e/values.yaml` overrides the chart's published-image
defaults so the dev tags are what the cluster runs.

## Repository layout

| Path | Contents |
|---|---|
| `api/v1alpha1` | The three CRD types and their kubebuilder markers. |
| `cmd/controller` | The controller manager. |
| `cmd/node-agent` | The per-node agent: quotas, mounts, capacity. |
| `cmd/lv-preflight` | An operator-side, read-only cluster check. Not shipped in any image. |
| `internal/policy` | Decisions only. Imports no client, manager or kernel seam. |
| `internal/controller` | The CSI Controller service, the reconcilers, the admission webhook and the metrics collectors. |
| `internal/node` | The node agent: volume and capacity reconcilers, the CSI Node service, and volume directories on disk. |
| `internal/csi` | What both CSI services share: the gRPC server, the Identity service and capability checks. |
| `internal/linux` | The kernel-facing seams: quota, mount, statfs. |
| `deploy/charts` | The Helm chart. |
| `deploy/kustomize` | The kustomize base, generated from the chart. |
| `test/` | API and webhook suites against a real apiserver, checks of the rendered manifests, and the e2e suite. |
| `hack/` | Lima VM definitions for the local development and e2e clusters, and the API reference generator. |
| `website/` | The documentation site. |

## Development

| Command | What it does |
|---|---|
| `make test` | Unit tests. No cluster, no root. |
| `make lint` | `go vet` and golangci-lint, each over both build-tag sets, plus `GOOS=linux` passes so the `//go:build linux` files are linted from a darwin machine too, then actionlint over the workflows and `helm lint` over the chart. |
| `make test-api` | envtest suites against a real apiserver. |
| `make test-integration` | Kernel-facing tests. Needs root and `xfsprogs`; builds its own loopback XFS. |
| `make test-e2e` | Run the suite against the k3s VM after `make e2e-vm` and `make e2e-deploy`. |
| `make verify-generated` | Fails if generated files are out of date. |
| `make verify-docs` | Regenerate the API reference and check it for drift. |
| `make docs-build` | Build the operator site with the extended Hugo version pinned in the Makefile. |
| `make lv-preflight` | Builds the operator-side check into `bin/`. |
| `make deps-outdated` | Lists newer versions of the direct dependencies, the tools and the website theme. Changes nothing. |
| `make deps-update` | Applies those updates to the direct dependencies and the tools, then regenerates. |

`make generate manifests deploy-manifests` regenerates everything derived
from `api/` and the chart. `verify-generated` is what stops a stale
artefact reaching a commit.
