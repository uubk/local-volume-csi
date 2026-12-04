# local-volume-csi

- Use [HACKING.md](HACKING.md) for the repository layout, toolchain and test environments. Keep working plans, specs, task notes and `.superpowers/`, `.amp`, `.claude` and similar directories out of commits. Update operator documentation when its contract changes; do not add pages to narrate implementation work.
- Write comments about current contracts, kernel behavior and non-obvious invariants. Leave milestones, review rounds and implementation history to Git. Comments on `api/v1alpha1` fields also become operator-facing API reference text.
- Keep `internal/policy` free of client, manager and kernel operations. Controllers and node agents supply observations and apply decisions. Use `internal/linux` for quota, statfs and mount syscalls.
- Use the controller-runtime logger supplied by the context or caller. Wire process loggers at the command entry points rather than falling back to a global logger inside a component.
- For Go changes, use `make test` and `make lint`. Plain unit tests skip envtest cases without apiserver assets: run `make test-api` for API and reconciliation changes. Kernel-facing changes need `make test-integration` on Linux; on macOS use the development VM described in HACKING.md.
- Edit CRD types and markers in `api/v1alpha1` and deployment templates in the Helm chart. Regenerate derived files with `make generate manifests deploy-manifests` and API reference pages with `make docs-api`. Include affected outputs with their sources; `make verify-generated` and `make verify-docs` check for drift on a clean checkout.
