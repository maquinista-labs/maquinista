BINARY := maquinista
BUILD_DIR := ./cmd/maquinista
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

# Dashboard UI slice (ADR-0019). The Next.js app lives in maquinista-ui/;
# the agent binary still embeds its packaged build output via
# internal/dashboard/standalone.tgz until MAQ-89 decommissions the serve path.
DASHBOARD_WEB_DIR  := maquinista-ui
DASHBOARD_NODE_MODULES := $(DASHBOARD_WEB_DIR)/node_modules
DASHBOARD_STANDALONE_TGZ := internal/dashboard/standalone.tgz
DASHBOARD_SOURCE_HASH := scripts/dashboard-source-hash.sh

# Freshness is content-based, NOT mtime-based: the tarball carries a
# SOURCE.sha stamp computed over every tracked UI source and build config.
# For content-only files a rename with identical bytes leaves the
# fingerprint (and the bundle) alone; src/app/ and public/ also hash their
# paths because those paths determine routes and served URLs. Any real
# source edit makes `dashboard-check` (and therefore `make ci` / deploy)
# fail until the bundle is repacked.

# Every Go source file the binary depends on. This keeps `make build`
# a true no-op when nothing changed and avoids false relinks when
# only tests under testdata/ touched.
GO_SRC := $(shell find . -type f -name '*.go' \
  -not -path './$(DASHBOARD_WEB_DIR)/*' \
  -not -path './maquinista-router/*' 2>/dev/null)

# Skip the Next.js pipeline (operator opt-out — the committed tarball at
# $(DASHBOARD_STANDALONE_TGZ) is used instead). A stale bundle is refused:
# SKIP_DASHBOARD=1 is only a "do not rebuild", never a "ship old UI" pass.
#   make build SKIP_DASHBOARD=1
SKIP_DASHBOARD ?=

# Force a target to be considered on every invocation. The tarball rule
# then decides freshness from content, not timestamps.
.PHONY: FORCE
FORCE:

.PHONY: build build-go test vet ci router-test ui-lint ui-build ui-test clean up down \
        dashboard-test dashboard-web-dev dashboard-web-test dashboard-check \
        dashboard-repack \
        dashboard-e2e dashboard-e2e-install mcp-maquinista brisar-bridge \
        guest-binaries

# Default target: one-shot fresh build. Re-runs npm ci only when
# package-lock.json changed; re-packages the standalone tarball only when
# the source fingerprint differs from the bundle's stamp; re-links the Go
# binary only when any .go changed. Zero wasted work on a no-op rebuild.
build: $(BINARY)

$(BINARY): $(GO_SRC) $(DASHBOARD_STANDALONE_TGZ)
	go build $(LDFLAGS) -o $(BINARY) $(BUILD_DIR)

# build-go skips the web pipeline (alias for SKIP_DASHBOARD=1).
# Useful for quick Go-only iteration; produces a binary with the
# currently-committed tarball (real or placeholder). Deploy additionally
# runs `make dashboard-check`, so this path cannot silently ship stale UI.
build-go:
	go build $(LDFLAGS) -o $(BINARY) $(BUILD_DIR)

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

# Content freshness check. Compares the fingerprint of the current tracked
# UI sources with the SOURCE.sha stamp inside the committed tarball. This is
# what makes a source edit visible: `make ci` and deploy both run it.
dashboard-check:
	@tgz="$(DASHBOARD_STANDALONE_TGZ)"; \
	want="$$(sh $(DASHBOARD_SOURCE_HASH))"; \
	stamp=""; \
	if [ -f "$$tgz" ]; then \
		stamp="$$(tar -xOzf "$$tgz" ./SOURCE.sha 2>/dev/null || true)"; \
		if [ -z "$$stamp" ]; then \
			stamp="$$(tar -xOzf "$$tgz" SOURCE.sha 2>/dev/null || true)"; \
		fi; \
	fi; \
	stamp="$$(printf '%s' "$$stamp" | tr -d '[:space:]')"; \
	if [ -z "$$stamp" ]; then \
		echo "error: $$tgz has no SOURCE.sha stamp — it predates content-gated bundles." >&2; \
		echo "       Run 'make dashboard-repack' to rebuild and stamp it." >&2; \
		exit 1; \
	fi; \
	if [ "$$want" != "$$stamp" ]; then \
		echo "error: dashboard bundle is stale — UI source hash mismatch." >&2; \
		echo "       sources:  $$want" >&2; \
		echo "       bundle:   $$stamp" >&2; \
		echo "       Run 'make dashboard-repack' to rebuild $$tgz from the current sources." >&2; \
		exit 1; \
	fi; \
	if [ -f "$(DASHBOARD_WEB_DIR)/SOURCE.sha" ]; then \
		file_stamp="$$(tr -d '[:space:]' < $(DASHBOARD_WEB_DIR)/SOURCE.sha)"; \
		if [ "$$want" != "$$file_stamp" ]; then \
			echo "error: $(DASHBOARD_WEB_DIR)/SOURCE.sha does not match the source tree or the bundle." >&2; \
			echo "       sources:  $$want" >&2; \
			echo "       stamp:    $$file_stamp" >&2; \
			echo "       Run 'make dashboard-repack' to refresh both." >&2; \
			exit 1; \
		fi; \
	fi; \
	echo ">>> dashboard bundle matches source ($$want)"

# Repack explicitly. The normal tarball rule is content-gated and a no-op
# when everything is fresh, so repacking a rename-with-identical-bytes does
# not churn the 19 MB artifact.
dashboard-repack: $(DASHBOARD_STANDALONE_TGZ)
	@echo ">>> dashboard bundle is up to date"

$(DASHBOARD_STANDALONE_TGZ): FORCE
ifeq ($(SKIP_DASHBOARD),)
	@tgz="$@"; want="$$(sh $(DASHBOARD_SOURCE_HASH))"; \
	stamp="$$(tar -xOzf "$$tgz" ./SOURCE.sha 2>/dev/null || true)"; \
	if [ -z "$$stamp" ]; then \
		stamp="$$(tar -xOzf "$$tgz" SOURCE.sha 2>/dev/null || true)"; \
	fi; \
	stamp="$$(printf '%s' "$$stamp" | tr -d '[:space:]')"; \
	if [ "$$want" = "$$stamp" ]; then \
		echo ">>> dashboard bundle fresh ($$want)"; \
		exit 0; \
	fi; \
	echo ">>> dashboard bundle stale (source $$want, bundle $${stamp:-<none>}) — rebuilding"; \
	if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1; then \
		echo "error: dashboard bundle is stale, but Node/npm are not installed." >&2; \
		echo "       Node 22+ is required to rebuild it. Install Node 22 and rerun:" >&2; \
		echo "         nvm install 22 && nvm use 22   # or: asdf install nodejs 22.23.5" >&2; \
		echo "         make dashboard-repack" >&2; \
		echo "       On a host without Node, build the bundle in CI, commit it, and deploy that." >&2; \
		exit 1; \
	fi; \
	node_major="$$(node -p 'Number(process.versions.node.split(".")[0])' 2>/dev/null || echo 0)"; \
	if [ "$$node_major" -lt 22 ]; then \
		echo "error: dashboard bundle is stale and $$(node --version) is too old; Node 22+ required." >&2; \
		echo "       Install Node 22 and rerun 'make dashboard-repack':" >&2; \
		echo "         nvm install 22 && nvm use 22   # or: asdf install nodejs 22.23.5" >&2; \
		exit 1; \
	fi; \
	$(MAKE) --no-print-directory $(DASHBOARD_NODE_MODULES) || exit $$?; \
	echo ">>> building Next.js standalone bundle"; \
	(cd $(DASHBOARD_WEB_DIR) && npm run build --silent) || exit $$?; \
	if [ ! -d $(DASHBOARD_WEB_DIR)/.next/standalone ]; then \
		echo "error: $(DASHBOARD_WEB_DIR)/.next/standalone missing after build" >&2; \
		exit 1; \
	fi; \
	if [ -d $(DASHBOARD_WEB_DIR)/public ]; then \
		rm -rf $(DASHBOARD_WEB_DIR)/.next/standalone/public && \
		cp -r $(DASHBOARD_WEB_DIR)/public $(DASHBOARD_WEB_DIR)/.next/standalone/public; \
	fi; \
	mkdir -p $(DASHBOARD_WEB_DIR)/.next/standalone/.next; \
	rm -rf $(DASHBOARD_WEB_DIR)/.next/standalone/.next/static; \
	cp -r $(DASHBOARD_WEB_DIR)/.next/static $(DASHBOARD_WEB_DIR)/.next/standalone/.next/static; \
	printf '%s\n' "$$want" > $(DASHBOARD_WEB_DIR)/SOURCE.sha; \
	cp $(DASHBOARD_WEB_DIR)/SOURCE.sha $(DASHBOARD_WEB_DIR)/.next/standalone/SOURCE.sha; \
	if tar --version 2>/dev/null | grep -q 'GNU tar'; then \
		tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner \
			-czf "$$tgz" -C $(DASHBOARD_WEB_DIR)/.next/standalone .; \
	else \
		tar -czf "$$tgz" -C $(DASHBOARD_WEB_DIR)/.next/standalone .; \
	fi; \
	echo ">>> packaged $$tgz ($$(du -h "$$tgz" | cut -f1)) stamp $$want"
else
	@tgz="$@"; want="$$(sh $(DASHBOARD_SOURCE_HASH))"; \
	stamp="$$(tar -xOzf "$$tgz" ./SOURCE.sha 2>/dev/null || true)"; \
	if [ -z "$$stamp" ]; then \
		stamp="$$(tar -xOzf "$$tgz" SOURCE.sha 2>/dev/null || true)"; \
	fi; \
	stamp="$$(printf '%s' "$$stamp" | tr -d '[:space:]')"; \
	if [ "$$want" != "$$stamp" ]; then \
		echo "error: dashboard bundle is stale — refusing SKIP_DASHBOARD=1." >&2; \
		echo "       sources:  $$want" >&2; \
		echo "       bundle:   $${stamp:-<none>}" >&2; \
		echo "       Run 'make dashboard-repack' with Node 22+, or deploy a bundle built in CI." >&2; \
		exit 1; \
	fi; \
	echo ">>> SKIP_DASHBOARD set — bundle is fresh ($$want), leaving $$tgz untouched"
endif

# npm ci guard. A sentinel file under node_modules tracks whether
# we've already installed the current package-lock.json. `npm ci` (not
# `npm install`) keeps the lockfile immutable during a build.
$(DASHBOARD_NODE_MODULES): $(DASHBOARD_WEB_DIR)/package-lock.json $(DASHBOARD_WEB_DIR)/package.json
	@if ! command -v node >/dev/null 2>&1 || ! command -v npm >/dev/null 2>&1; then \
		echo "error: Node/npm not on PATH; Node 22+ is required for the UI build." >&2; \
		echo "       Install with: nvm install 22 && nvm use 22 (or asdf install nodejs 22.23.5)" >&2; \
		exit 1; \
	fi; \
	node_major="$$(node -p 'Number(process.versions.node.split(".")[0])' 2>/dev/null || echo 0)"; \
	if [ "$$node_major" -lt 22 ]; then \
		echo "error: $$(node --version) is too old; Node 22+ is required for the UI build." >&2; \
		echo "       Install with: nvm install 22 && nvm use 22 (or asdf install nodejs 22.23.5)" >&2; \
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

# maquinista-ui owns its lint/build pipeline. `make build` additionally
# packages the standalone output into the agent's go:embed tarball.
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
# `make vet` and is not weakened by this alias. `ui-test` is in the list on
# purpose (MAQ-85 review round 3): lint + build prove the UI type-checks and
# compiles, not that its tests pass — an aggregate gate that skips them is
# weaker than the slice it claims to cover. `dashboard-check` runs first so
# an edited UI source fails immediately, naming the stale committed bundle,
# instead of spending minutes building the slice before noticing.
ci: dashboard-check test vet router-test ui-lint ui-build ui-test

clean:
	rm -f $(BINARY)
	rm -rf $(DASHBOARD_WEB_DIR)/.next $(DASHBOARD_NODE_MODULES) \
	       $(DASHBOARD_WEB_DIR)/playwright-report \
	       $(DASHBOARD_WEB_DIR)/test-results

# --- dashboard targets -----------------------------------------------------

# Go-side dashboard tests (supervisor, config, CLI, integration).
dashboard-test:
	go test -race ./cmd/maquinista/ ./internal/dashboard/ ./internal/config/ -timeout 120s

# Run the Next.js dev server (HMR). Not part of `make build`.
dashboard-web-dev: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm run dev

# Vitest unit / component tests.
dashboard-web-test: $(DASHBOARD_NODE_MODULES)
	cd $(DASHBOARD_WEB_DIR) && npm test

# Playwright end-to-end. Boots Postgres + maquinista + browser, drives
# real user journeys. Requires Playwright browser binaries; install
# once with `make dashboard-e2e-install` (sudo).
dashboard-e2e: $(DASHBOARD_NODE_MODULES) $(DASHBOARD_STANDALONE_TGZ)
	cd $(DASHBOARD_WEB_DIR) && npx playwright test

# Install Playwright's browser binaries + OS libs (requires sudo).
dashboard-e2e-install:
	cd $(DASHBOARD_WEB_DIR) && npx playwright install --with-deps

# --- infrastructure --------------------------------------------------------

up:
	docker compose -f docker/docker-compose.yml up -d

down:
	docker compose -f docker/docker-compose.yml down
