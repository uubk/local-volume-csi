GO ?= go
LIMA_VM ?= local-volume-dev

.PHONY: test
test:
	$(GO) test ./... -race -count=1

# `sudo -E` preserves the environment but NOT PATH — sudo resets it to
# secure_path, which does not include /usr/local/go/bin. Resolve the
# toolchain here so the target works regardless of how sudo is configured.
GO_BIN := $(shell command -v $(GO) 2>/dev/null)

.PHONY: test-integration
test-integration:
	@test -n "$(GO_BIN)" || { echo "go not found on PATH"; exit 1; }
	sudo -E $(GO_BIN) test ./internal/linux/... ./internal/node/volumefs/... ./internal/node/csi/... ./internal/node/probe/... -race -count=1 -v
	# internal/node/agent is deliberately NOT in the package list above: its ~60
	# envtest-gated cases each emit a SKIP, which drowns the one SKIP this target
	# actually wants to watch. Narrowed by a naming convention instead — a Linux-only
	# test that talks to a real kernel/XFS loopback is named TestRealXFS*, so keep
	# naming them that way or this line silently skips them.
	sudo -E $(GO_BIN) test ./internal/node/agent/... -run '^TestRealXFS' -race -count=1 -v

# Cross-lint Linux sources with a host binary. GOOS=linux go tool would
# build a Linux linter and try to execute it on macOS.
GOLANGCI := bin/golangci-lint
$(GOLANGCI): go.mod go.sum
	@mkdir -p bin
	$(GO) build -o $@ github.com/golangci/golangci-lint/v2/cmd/golangci-lint

.PHONY: lint
lint: $(GOLANGCI)
	$(GO) vet ./...
	# The e2e package is behind //go:build e2e. Without this pass the build tag would
	# hide it from the linter as well, and it would rot uncompiled.
	$(GO) vet -tags e2e ./...
	# vet reads the same host-GOOS package set golangci-lint does, so the two
	# passes above are as blind to //go:build linux as the two below were.
	#
	# One cross-GOOS vet pass, not two: the e2e tag exists to reveal test/e2e,
	# and nothing under test/e2e carries a GOOS constraint, so a
	# `GOOS=linux ... -tags e2e` vet would re-check exactly what these three
	# passes already cover. Add it the day an e2e file becomes linux-only.
	GOOS=linux $(GO) vet ./...
	$(GO) tool golangci-lint run
	# Second pass for the same reason the vet pass above has one: test/e2e
	# is behind //go:build e2e, so the default run cannot see it at all.
	$(GO) tool golangci-lint run --build-tags e2e
	# The cross-GOOS passes. See the $(GOLANGCI) rule above for why these use a
	# built binary where the two passes above use `go tool`.
	#
	# There is deliberately NO matching GOOS=darwin pass, even though five
	# files are !linux-gated and so invisible to these two. Between a
	# developer's `make lint` (darwin, the two host passes above) and CI's
	# `make lint` (linux, where the host passes ARE the linux passes), both
	# sides of every build constraint in this repository get linted. A third
	# pass would only re-lint on the runner what the developer already ran.
	GOOS=linux $(GOLANGCI) run
	GOOS=linux $(GOLANGCI) run --build-tags e2e
	$(GO) tool actionlint
	# helm lint lives here rather than as a separate CI step so the
	# CI-invokes-make rule holds for it too.
	# Spelled through the HELM variable rather than as a second literal
	# `go tool helm`: one spelling of the tool, so overriding HELM changes
	# what gets linted as well as what gets templated.
	$(HELM) lint $(CHART_DIR)

# lv-preflight is an OPERATOR tool: run from a laptop against the operator's
# own kubeconfig, never shipped in the pod. It gets no ServiceAccount and is
# deliberately absent from .ko.yaml and the `images` target — it is not a
# container. Its `check` probes run the node-agent image (`node-agent probe`).
#
# LV_PREFLIGHT_VERSION stamps the binary's --version output. `git describe` with
# no tags yet returns the short SHA, which is why --always is there; the
# `|| echo dev` fallback covers a tarball with no .git.
#
# The leading `v` is stripped for the same reason release.yml strips it from
# the tag: there is ONE form of this field, the bare one. Once v0.1.0 exists,
# git describe starts answering `v0.1.0-5-gabc1234`, and without the patsubst
# a locally built binary would report a v-prefixed version while every
# released one reports a bare one -- two spellings of the same thing, which is
# exactly what the release workflow's $VERSION rule exists to prevent. A
# describe that falls through to a short SHA or to `dev` is untouched: neither
# can begin with a v.
LV_PREFLIGHT_VERSION ?= $(patsubst v%,%,$(shell git describe --tags --always --dirty 2>/dev/null || echo dev))

.PHONY: lv-preflight
lv-preflight:
	@mkdir -p bin
	$(GO) build -trimpath -ldflags "-s -w -X main.version=$(LV_PREFLIGHT_VERSION)" \
		-o bin/lv-preflight ./cmd/lv-preflight
	@echo "wrote bin/lv-preflight ($(LV_PREFLIGHT_VERSION))"

# CI's cross-compilation check that lv-preflight still builds for the
# operator's laptop. Nothing else in this repository targets a non-Linux
# GOOS; this target exists so that check goes through `make` like every
# other CI step instead of invoking `go build` directly in the workflow.
.PHONY: lv-preflight-darwin
lv-preflight-darwin:
	GOOS=darwin GOARCH=arm64 $(GO) build -o /dev/null ./cmd/lv-preflight

.PHONY: dev-vm
dev-vm:
	limactl start --name=$(LIMA_VM) hack/lima-dev.yaml || limactl start $(LIMA_VM)
	@echo "Enter with: limactl shell $(LIMA_VM)"

.PHONY: dev-vm-test
dev-vm-test:
	limactl shell $(LIMA_VM) -- bash -lc 'cd $(PWD) && make test-integration'

# Image build. ko needs no daemon: both binaries are statically linked
# (see test/deploy.TestBothCommandsBuildStaticallyWithoutCgo),
# so it lays them straight onto a distroless base pinned in .ko.yaml.
#
# KO_DOCKER_REPO is required by ko even with --push=false, where it only
# names the image. Nothing is pushed and no registry is contacted for
# our own layers.
KO           ?= go tool ko
KO_DOCKER_REPO ?= local-volume
IMAGE_DIR    ?= bin/images
IMAGE_PLATFORM ?= linux/$(shell go env GOARCH)
# --tags gives a DETERMINISTIC reference. ko's default tag is derived
# from the build, which would change on every commit and leave
# values.yaml naming an image that no longer exists.
IMAGE_TAG    ?= dev

.PHONY: images
images:
	@mkdir -p $(IMAGE_DIR)
	KO_DOCKER_REPO=$(KO_DOCKER_REPO) $(KO) build ./cmd/controller \
		--push=false --platform=$(IMAGE_PLATFORM) --base-import-paths \
		--tags=$(IMAGE_TAG) --tarball=$(IMAGE_DIR)/controller.tar
	KO_DOCKER_REPO=$(KO_DOCKER_REPO) $(KO) build ./cmd/node-agent \
		--push=false --platform=$(IMAGE_PLATFORM) --base-import-paths \
		--tags=$(IMAGE_TAG) --tarball=$(IMAGE_DIR)/node-agent.tar
	@echo "wrote $(IMAGE_DIR)/controller.tar $(IMAGE_DIR)/node-agent.tar as :$(IMAGE_TAG)"

E2E_VM          ?= local-volume-e2e
E2E_KUBECONFIG  ?= $(PWD)/bin/e2e.kubeconfig
# The only host binary this repo needs that is not `go tool`-pinned.
# Used solely to force and await a rollout; nothing is templated with it.
KUBECTL         ?= kubectl

# How a command reaches the NODE. Locally the node is the Lima VM and the
# suite runs on the host outside it, so node commands go through
# `limactl shell`; on a CI runner the runner IS the node, so NODE_SH is
# plain `sudo`. The sudo lives in the variable rather than in the recipe so
# that the CI value is `sudo` and not `sudo sudo`.
#
# The Go suite has the same switch, spelled E2E_NODE_EXEC
# (test/e2e/nodeexec). Two variables rather than one because they are read
# by two different things -- make and the test binary -- and both defaults
# say lima. .github/workflows/e2e.yml sets both.
NODE_SH ?= limactl shell $(E2E_VM) -- sudo

# Passed through to the suite by test-e2e. Empty means lima; see
# test/e2e/nodeexec for the accepted values.
E2E_NODE_EXEC ?=

.PHONY: e2e-vm
e2e-vm:
	limactl start --name=$(E2E_VM) hack/lima-k3s.yaml || limactl start $(E2E_VM)
	@mkdir -p bin
	limactl shell $(E2E_VM) -- cat /etc/rancher/k3s/k3s.yaml > $(E2E_KUBECONFIG)
	@echo "wrote $(E2E_KUBECONFIG)"

# Loads the ko-built tarballs into k3s's containerd. The repo is mounted
# at the same absolute path inside the VM, so no copy is needed.
.PHONY: e2e-load
e2e-load: images
	$(NODE_SH) k3s ctr images import $(PWD)/$(IMAGE_DIR)/controller.tar
	$(NODE_SH) k3s ctr images import $(PWD)/$(IMAGE_DIR)/node-agent.tar

# DEPENDS ON e2e-load and RESTARTS both workloads afterwards; neither is redundant.
# IMAGE_TAG is constant and pullPolicy is IfNotPresent, so a helm upgrade after a Go
# change renders a byte-identical pod spec and the running pods keep the old image —
# a rollout restart is what turns the import into running code.
#
# `rollout status` after each restart is what makes this synchronous: --wait above only
# waits for the release as helm installed it.
.PHONY: e2e-deploy
e2e-deploy: e2e-load
	# Helm resolves kinds before it creates resources. On first install, let
	# Helm own the CRDs and wait for webhook readiness before adding the pool.
	# Skip bootstrap on upgrade so an existing pool is never toggled off.
	KUBECONFIG=$(E2E_KUBECONFIG) $(HELM) status local-volume-csi --namespace kube-system >/dev/null 2>&1 || \
		KUBECONFIG=$(E2E_KUBECONFIG) $(HELM) install local-volume-csi $(CHART_DIR) \
			--namespace kube-system \
			--values test/e2e/values.yaml \
			--set pool.enabled=false \
			--wait --timeout 5m
	KUBECONFIG=$(E2E_KUBECONFIG) $(HELM) upgrade --install local-volume-csi $(CHART_DIR) \
		--namespace kube-system \
		--values test/e2e/values.yaml \
		--wait --timeout 5m
	KUBECONFIG=$(E2E_KUBECONFIG) $(KUBECTL) -n kube-system rollout restart \
		deployment/local-volume-csi-controller daemonset/local-volume-csi-node
	KUBECONFIG=$(E2E_KUBECONFIG) $(KUBECTL) -n kube-system rollout status \
		deployment/local-volume-csi-controller --timeout=5m
	KUBECONFIG=$(E2E_KUBECONFIG) $(KUBECTL) -n kube-system rollout status \
		daemonset/local-volume-csi-node --timeout=5m

# Run e2e-deploy after a Go change; keep test-e2e independently rerunnable.
# The timeout allows 1600s for scenarios, 300s for a stalled wait and 660s for
# pool teardown. A stalled legacy provisioner teardown can exceed that budget.
.PHONY: test-e2e
test-e2e:
	# -C with no package argument, so `go test` STREAMS the -v output: given two or
	# more packages it buffers each until it finishes, and CI then stamps every line
	# of a 45-minute run with the same timestamp. test/e2e/nodeexec is an untagged
	# unit package; `make test` runs it.
	E2E_KUBECONFIG=$(E2E_KUBECONFIG) E2E_VM=$(E2E_VM) E2E_NODE_EXEC=$(E2E_NODE_EXEC) $(GO) test -C test/e2e -tags e2e -count=1 -v -timeout 50m

.PHONY: e2e-down
e2e-down:
	limactl stop $(E2E_VM) || true

CONTROLLER_GEN ?= go tool controller-gen
SETUP_ENVTEST  ?= go tool setup-envtest
ENVTEST_K8S_VERSION ?= 1.27.1

.PHONY: generate
generate:
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

.PHONY: manifests
manifests:
	$(CONTROLLER_GEN) crd paths="./api/..." output:crd:artifacts:config=config/crd/bases

HELM        ?= go tool helm
CHART_DIR   ?= deploy/charts/local-volume-csi
BASE_DIR    ?= deploy/kustomize/base
# The chart's CRDs are templates now, not a crds/ directory, so that crds.install
# can gate them. See values.yaml's crds block for what that costs and buys.
CRD_TPL_DIR ?= $(CHART_DIR)/templates/crds

# deploy-manifests regenerates everything downstream of the chart, which is the single
# source of truth. The kustomize base is `helm template` output and the CRD copies are
# config/crd/bases -- verbatim under $(BASE_DIR)/crds, and wrapped in the crds.install
# guard under $(CRD_TPL_DIR). All of it is diff-guarded by verify-deploy.
#
# EVERY render below pins --set crds.install=false. That now MATCHES the chart default
# and is kept explicit anyway, for the same reason the kustomize base lists its CRDs as
# ordinary resources: what is generated here is read as a set of workload objects, by
# kustomize and by test/deploy, and 63KB of CRD in front of them serves neither. Saying
# it out loud means a future change to the default cannot silently rewrite every
# generated file. The rendered CRDs are asserted where they are the subject rather than
# the backdrop -- test/deploy/crds_test.go renders both flag values itself, because a
# file generated with the flag off can say nothing about the flag on.
#
# --kube-version is pinned to ENVTEST_K8S_VERSION because helm's Capabilities otherwise
# default to a hardcoded v1.20.0, which Chart.yaml's own kubeVersion rejects.
# rather than inventing a second literal.
# Three further renders carry assertions the default one cannot. all-enabled turns on
# the pool template.
#
# cert-manager exercises the opt-in path: the Issuer and Certificate templates, the
# inject-ca-from annotation, and the controller's own cert-dir flag and volume mount.
#
# webhook-disabled is the OFF half, and exists because of a defect that reached a live
# rollout: gating --webhook-enabled itself on webhook.enabled made the binary fall back
# to its own default of true and then demand flags the same render had correctly
# omitted, crash-looping the whole controller over a subsystem the operator had turned
# off. All three other renders have the webhook on, so none of them can see it.
.PHONY: deploy-manifests
deploy-manifests:
	@rm -rf $(CRD_TPL_DIR) $(BASE_DIR)/crds
	@mkdir -p $(CRD_TPL_DIR) $(BASE_DIR)/crds
	# The chart's copies are the same bytes with one guard line before and one after,
	# and nothing else: config/crd/bases stays the only place a CRD is authored, and a
	# `git diff` over these files still shows the schema change rather than a re-render.
	@for f in config/crd/bases/*.yaml; do \
		{ echo '{{- if .Values.crds.install }}'; cat $$f; echo '{{- end }}'; } \
			> $(CRD_TPL_DIR)/$$(basename $$f); \
	done
	cp config/crd/bases/*.yaml $(BASE_DIR)/crds/
	$(HELM) template local-volume-csi $(CHART_DIR) \
		--namespace kube-system --set crds.install=false \
		--kube-version=$(ENVTEST_K8S_VERSION) > $(BASE_DIR)/resources.yaml
	@mkdir -p test/deploy/testdata
	$(HELM) template local-volume-csi $(CHART_DIR) \
		--namespace kube-system --set crds.install=false \
		--kube-version=$(ENVTEST_K8S_VERSION) \
		--set pool.enabled=true > test/deploy/testdata/all-enabled.yaml
	$(HELM) template local-volume-csi $(CHART_DIR) \
		--namespace kube-system --set crds.install=false \
		--kube-version=$(ENVTEST_K8S_VERSION) \
		--set webhook.certManager.enabled=true > test/deploy/testdata/cert-manager.yaml
	$(HELM) template local-volume-csi $(CHART_DIR) \
		--namespace kube-system --set crds.install=false \
		--kube-version=$(ENVTEST_K8S_VERSION) \
		--set webhook.enabled=false > test/deploy/testdata/webhook-disabled.yaml

# Caught: a chart edit that was never regenerated and committed, and committed drift in
# the generated file itself.
#
# NOT caught: an uncommitted local hand-edit to the generated paths. deploy-manifests
# is a prerequisite, so regeneration silently overwrites the edit before `git diff`
# sees it — which is correct, since an uncommitted edit to a generated file is scratch
# work.
.PHONY: verify-deploy
verify-deploy: deploy-manifests
	@if ! git diff --quiet --exit-code $(CRD_TPL_DIR) $(BASE_DIR) test/deploy/testdata; then \
		echo "deployment manifests are out of date; run 'make deploy-manifests' and commit the result"; \
		git --no-pager diff --stat $(CRD_TPL_DIR) $(BASE_DIR) test/deploy/testdata; \
		exit 1; \
	fi
	@echo "deployment manifests are current"

.PHONY: envtest
envtest:
	@$(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(PWD)/bin -p path

# Leave enough time per package for its own waits to report the last observed state.
.PHONY: test-api
test-api: verify-generated
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(PWD)/bin -p path)" \
		$(GO) test ./test/api/... ./internal/node/agent/... ./internal/controller/... ./internal/node/csi/... ./test/webhook/... ./internal/policy/... -count=1 -v -timeout 15m

# Do not diff deploy/ wholesale: it also contains the hand-written chart templates.
.PHONY: verify-generated
verify-generated: generate manifests deploy-manifests
	@if ! git diff --quiet --exit-code api/ config/ $(CRD_TPL_DIR) $(BASE_DIR) test/deploy/testdata; then \
		echo "generated files are out of date; run 'make generate manifests deploy-manifests' and commit the result"; \
		git --no-pager diff --stat api/ config/ $(CRD_TPL_DIR) $(BASE_DIR) test/deploy/testdata; \
		exit 1; \
	fi
	@echo "generated files are current"

# Hugo is the ONE tool this repository does not pin in go.mod's tool block.
# Pinning it would pull Hugo's dependency tree into a Kubernetes driver's
# go.sum, and `go tool hugo` builds the non-extended Hugo, which cannot
# compile Hextra's SCSS. The version is pinned in .github/workflows/docs.yml;
# docs-build compares $(HUGO)'s reported version against HUGO_VERSION below
# and warns, rather than fails, on a mismatch -- a contributor one patch or
# minor ahead of CI is almost certainly fine, and a hard failure would block
# every local build over a version CI will build correctly regardless.
HUGO          ?= hugo
HUGO_VERSION  ?= 0.166.0
WEBSITE_DIR   ?= website
CRD_REF_DOCS  ?= go tool crd-ref-docs

# One page per KIND, not crd-ref-docs' default one page per API version.
#
# That is what lets Hugo's own `aliases:` serve the redirects: an alias
# redirects to a PAGE, so a single page with per-kind anchors could not be
# addressed by `/LocalVolume`. Splitting costs a small program and removes
# the need for hand-written static redirect stubs entirely -- see
# hack/splitapidocs for why that program has to walk crd-ref-docs' own
# "_Appears in:_" backlinks rather than just cutting the file at each kind
# heading.
.PHONY: docs-api
docs-api:
	@mkdir -p $(WEBSITE_DIR)/content/docs/api
	@tmp=$$(mktemp); \
	trap 'rm -f "$$tmp"' EXIT; \
	$(CRD_REF_DOCS) --source-path=./api --config=hack/crd-ref-docs.yaml \
		--templates-dir=hack/crd-ref-docs-templates \
		--renderer=markdown --output-path="$$tmp" && \
	$(GO) run ./hack/splitapidocs -in "$$tmp" -out $(WEBSITE_DIR)/content/docs/api

# Mirrors verify-generated deliberately: this repository already
# diff-guards its CRDs, its chart renders and its kustomize base, and a
# generated docs page that can silently drift from the Go types would be
# the one exception.
#
# `git status`, not `git diff --quiet`: this directory's page-per-kind list
# is derived (splitapidocs walks whatever kinds crd-ref-docs found), not
# hardcoded, precisely so a new CRD gets its own page automatically -- but
# `git diff` ignores untracked files, so a new kind's freshly generated
# page sat there unstaged and this guard still said "current". `git
# status --porcelain --untracked-files=all` sees an untracked page the
# same as a modified tracked one.
.PHONY: verify-docs
verify-docs: docs-api
	@changes="$$(git status --porcelain --untracked-files=all -- $(WEBSITE_DIR)/content/docs/api)" \
		|| { echo "verify-docs: git status failed, so staleness could not be checked"; exit 1; }; \
	if [ -n "$$changes" ]; then \
		echo "the API reference is out of date; run 'make docs-api' and commit the result"; \
		echo "$$changes"; \
		exit 1; \
	fi
	@echo "the API reference is current"

# Shared by docs-build and docs-serve: both invoke $(HUGO) directly, and
# without this a missing or non-extended Hugo surfaces as a raw SCSS
# compile error deep in Hextra's templates instead of the sentence below.
# docs-serve is what a contributor writing documentation reaches for
# first, so it needs the same guard docs-build already had, not a
# duplicate of it.
define require-extended-hugo
	@command -v $(HUGO) >/dev/null || { \
		echo "hugo not found. This is the one tool not pinned in go.mod -- see the comment above."; \
		echo "Install the EXTENDED build (Hextra needs its SCSS): brew install hugo"; \
		exit 1; }
	@$(HUGO) version | grep -q extended || { \
		echo "hugo is installed but not the extended build; Hextra's SCSS will not compile."; \
		exit 1; }
endef

.PHONY: docs-build
docs-build:
	$(require-extended-hugo)
	@got="$$($(HUGO) version | sed -n 's/^[Hh]ugo v\([0-9.]*\).*/\1/p')"; \
	if [ -z "$$got" ]; then \
		echo "warning: could not parse a version out of '$(HUGO) version'; skipping the HUGO_VERSION=$(HUGO_VERSION) check"; \
	elif [ "$$got" != "$(HUGO_VERSION)" ]; then \
		echo "warning: $(HUGO) reports version $$got, but HUGO_VERSION is $(HUGO_VERSION) (the version CI builds against); the site should still build, but a template needing a newer Hugo may not"; \
	fi
	cd $(WEBSITE_DIR) && $(HUGO) --minify

.PHONY: docs-serve
docs-serve:
	$(require-extended-hugo)
	cd $(WEBSITE_DIR) && $(HUGO) server --buildDrafts

# Lists newer versions of the direct dependencies, the `go tool` tools and the
# website's theme. Changes nothing: apply one with `go get <module>@<version>`
# followed by `go mod tidy`.
DEPS_UPDATE := {{if .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}
.PHONY: deps-outdated
deps-outdated:
	@echo "direct dependencies:"
	@$(GO) list -m -u -f '{{if and .Update (not .Indirect) (not .Main)}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' all
	@echo "tools:"
	@$(GO) list -m -u -f '$(DEPS_UPDATE)' $$($(GO) list -f '{{.Module.Path}}' tool | sort -u)
	@echo "website:"
	@cd $(WEBSITE_DIR) && $(GO) list -m -u -f '$(DEPS_UPDATE)' all

# Applies what deps-outdated lists for the direct dependencies and the tools,
# then regenerates. The website theme is left alone.
.PHONY: deps-update
deps-update:
	@mods="$$($(GO) list -m -u -f '{{if and .Update (not .Indirect) (not .Main)}}{{.Path}}@{{.Update.Version}}{{end}}' all; \
		$(GO) list -m -u -f '{{if .Update}}{{.Path}}@{{.Update.Version}}{{end}}' $$($(GO) list -f '{{.Module.Path}}' tool | sort -u))"; \
	if [ -z "$$mods" ]; then echo "nothing to update"; exit 0; fi; \
	echo "go get $$mods"; $(GO) get $$mods
	$(GO) mod tidy
	$(MAKE) generate manifests deploy-manifests
