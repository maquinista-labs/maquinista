BINARY := maquinista
BUILD_DIR := ./cmd/maquinista
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

# The UI is a separate vertical slice (ADR-0019). The agent binary no longer
# embeds or serves it (MAQ-89); `maquinista-ui` is built and deployed on
# brisakube by its own Dockerfile / k8s manifests.
DASHBOARD_WEB_DIR := maquinista-ui
DASHBOARD_NODE_MODULES := $(DASHBOARD_WEB_DIR)/node_modules

# Every Go source file the binary depends on. This keeps `make build`
# a true no-op when nothing changed and avoids false relinks when
# only tests under testdata/ touched.
GO_SRC := $(shell find . -type f -name '*.go' \
  -not -path './$(DASHBOARD_WEB_DIR)/*' \
  -not -path './maquinista-router/*' 2>/dev/null)

.PHONY: build build-go test vet ci router-test ui-lint ui-build ui-test clean up down \
        dashboard-web-dev dashboard-web-test \
        dashboard-e2e dashboard-e2e-install e2e-visual e2e-visual-update \
        e2e-visual-report mcp-maquinista brisar-bridge guest-binaries

# Default target: one-shot incremental agent build.
build: $(BINARY)

$(BINARY): $(GO_SRC)
	go build $(LDFLAGS) -o $(BINARY) $(BUILD_DIR)

# build-go is an explicit alias for the Go-only build (the UI is never part
# of the agent link anymore).
build-go: $(BINARY)

# mcp-maquinista: the ADR-0015 MCP stdio shim (tools 1:1 over the
# gateway). Built separately from the orchestrator binary — it ships
# to client hosts (e.g. the Hermes box), not to barceloneta.
mcp-maquinista:
	go build $(LDFLAGS) -o mcp-maquinista ./cmd/mcp-maquinista

# guest-binaries: the microVM guest-side statics for mkrootfs.sh
# (CGO_ENABLED=0: Alpine has no glibc — the mkrootfs static check
# refuses anything else). guestagent is PID 1's channel set; vsockdone
# is the MAQ-303 completion verb the rootfs bakes behind the
# `maquinista-done` shim. Build into the sandbox assets dir:
#   make guest-binaries ASSETS_OUT=~/.sandbox-assets
ASSETS_OUT ?= ~/sandbox-assets
guest-binaries:
	CGO_ENABLED=0 GOOS=linux go build $(LDFLAGS) -o $(ASSETS_OUT)/guestagent ./internal/sandbox/firecracker/guestagent
	CGO_ENABLED=0 GOOS=linux go build $(LDFLAGS) -o $(ASSETS_OUT)/vsockdone ./cmd/vsockdone

# brisar-bridge: the ADR-0014 P1 tenant-brain runner (B1 transcript-compat
# bridge). Built separately — install on the boxes that run brisar agents
# (barceloneta today; the P3 microVM rootfs bakes its own static build).
brisar-bridge:
	CGO_ENABLED=0 go build $(LDFLAGS) -o brisar-bridge ./cmd/brisar-bridge

# npm ci guard. A sentinel file under node_modules tracks whether
# we've already installed the current package-lock.json. `npm ci` (not
# `npm install`) keeps the lockfile immutable during a build.
$(DASHBOARD_NODE_MODULES): $(DASHBOARD_WEB_DIR)/package-lock.json $(DASHBOARD_WEB_DIR)/package.json
	@if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1; then \
		echo "error: Node/npm not on PATH; Node 22+ is required for the UI build." >&2; \
		exit 1; \
	fi; \
	node_major="$$(node -p 'Number(process.versions.node.split(".")[0])' 2>/dev/null || echo 0)"; \
	if [ "$$node_major" -lt 22 ]; then \
		echo "error: $$(node --version) is too old; Node 22+ is required for the UI build." >&2; \
		exit 1; \
	fi
	@echo ">>> npm ci in $(DASHBOARD_WEB_DIR)"
	@cd $(DASHBOARD_WEB_DIR) && npm ci --silent
	@touch $@

test:
	go test ./...

vet:
	go vet ./...

# --- slice gates (ADR-0019 / MAQ-85) ---------------------------------------

# maquinista-router is a separate Go module, so the root `go test ./...`
# does not descend into it.
router-test:
	cd maquinista-router && go test ./...

ui-lint: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm run lint

ui-build: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm run build

# Vitest unit/component suite for the UI slice. Aliased so `ci` aggregates
# slice gates by slice name while the recipe keeps living on the name the
# CI workflow calls (dashboard-web-test).
ui-test: dashboard-web-test

# Aggregate slice gate. The pipeline harness / CI runner invokes the same
# per-slice targets independently; the agent gate itself stays `make test` +
# `make vet` and is not weakened by this alias.
#
# e2e-visual is deliberately not wired in yet: the baseline set is bootstrapped
# by an explicit `make e2e-visual-update` on a host with Docker + browsers,
# reviewed and committed with the UI route PR that needs it. Enabling the gate
# for every UI PR is a separate rollout decision, not a side effect of a
# baseline refresh.
ci: test vet router-test ui-lint ui-build ui-test

clean:
	rm -f $(BINARY)
	rm -rf $(DASHBOARD_WEB_DIR)/.next $(DASHBOARD_NODE_MODULES) \
	       $(DASHBOARD_WEB_DIR)/playwright-report \
	       $(DASHBOARD_WEB_DIR)/test-results \
	       $(DASHBOARD_WEB_DIR)/tests/e2e/.artifacts

# --- UI targets ------------------------------------------------------------

# Run the Next.js dev server (HMR). Not part of `make build`.
dashboard-web-dev: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm run dev

# Vitest unit / component tests.
dashboard-web-test: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm test

# Playwright end-to-end. Boots Postgres + gateway/router + Next standalone,
# drives real user journeys. Requires Playwright browser binaries; install
# once with `make dashboard-e2e-install` (sudo).
dashboard-e2e: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && E2E_VISUAL=0 E2E_VISUAL_UPDATE=0 npx playwright test

# Visual evidence gate (MAQ-376): capture every dashboard route in both
# Playwright projects, compare against the committed baselines under
# maquinista-ui/tests/e2e/__screenshots__, and write a per-run manifest under
# maquinista-ui/tests/e2e/.artifacts/<sha>/. Any route above the 0.10% pixel
# threshold exits non-zero. This target NEVER writes a baseline.
#
# Flow videos are opt-in: `E2E_VIDEO=1 make e2e-visual`.
#
# E2E_VISUAL_UPDATE is pinned to 0 so an ambient value from a developer shell
# can never turn this gate into a baseline refresh. Only the explicit
# e2e-visual-update target sets it to 1.
e2e-visual: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && E2E_VISUAL=1 E2E_VISUAL_UPDATE=0 npx playwright test tests/e2e/visual.spec.ts
	cd $(DASHBOARD_WEB_DIR) && node scripts/visual-verify.mjs

# Explicit baseline refresh. Run this by hand after reviewing the diff, then
# commit the PNGs with the same PR. Never part of `ci` or `e2e-visual`.
e2e-visual-update: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && E2E_VISUAL=1 E2E_VISUAL_UPDATE=1 npx playwright test tests/e2e/visual.spec.ts
	cd $(DASHBOARD_WEB_DIR) && node scripts/visual-verify.mjs

# Append/replace the PR body's `## Evidence` block from the latest (or SHA=
# supplied) manifest. PR=<number> selects a PR when the current branch has
# more than one; GH auth is the ambient `gh` identity.
e2e-visual-report: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && node scripts/visual-report.mjs \
		$(if $(SHA),--sha $(SHA),) $(if $(PR),--pr $(PR),) \
		$(if $(NO_PUBLISH),--no-publish,)

# Install Playwright's browser binaries + OS libs (requires sudo).
dashboard-e2e-install:
	cd $(DASHBOARD_WEB_DIR) && npx playwright install --with-deps

# --- infrastructure --------------------------------------------------------

up:
	docker compose -f docker/docker-compose.yml up -d

down:
	docker compose -f docker/docker-compose.yml down
