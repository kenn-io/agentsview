.DEFAULT_GOAL := help

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

# Public PostHog ingest key.
POSTHOG_PROJECT_KEY ?= phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf

# Who ships the binary: a package manager such as "homebrew", or "kenn" for
# official direct downloads. Package-manager builds refuse to self-update and
# point users at the package manager.
DISTRIBUTION ?=
BINDIR ?= .

# Recursive (=) so target-specific DISTRIBUTION values reach the linker.
LDFLAGS = -X main.version=$(VERSION) \
          -X main.commit=$(COMMIT) \
          -X main.buildDate=$(BUILD_DATE) \
          -X main.distribution=$(DISTRIBUTION) \
          -X go.kenn.io/kit/telemetry/posthog.distribution=$(DISTRIBUTION) \
          -X go.kenn.io/kit/telemetry/posthog.projectKey=$(POSTHOG_PROJECT_KEY)

LDFLAGS_RELEASE = $(LDFLAGS) -s -w
DESKTOP_DIST_DIR := dist/desktop
GOLANGCI_LINT_VERSION ?= v2.14.0
# Isolate each checkout from stale sibling-worktree fixes and issue positions.
GOLANGCI_LINT_CACHE ?= $(CURDIR)/.golangci-cache
export GOLANGCI_LINT_CACHE
CUSTOM_GCL := ./custom-gcl
# Kit checkers are `tool` directives in tools/go.mod, verified by tools/go.sum.
# `go run module/pkg@version` would also fetch and verify the newest kit
# go.mod to look for a deprecation notice, so it fails while a fresh kit
# release is missing from the checksum database. `go tool` builds only the
# pinned graph.
KIT_TOOL := go tool -modfile=tools/go.mod
GOEXE := $(shell go env GOEXE)
PRICING_SNAPSHOT_FILE := internal/pricing/snapshot/litellm_snapshot.json.gz

# sqlite-vec's cgo bindings #include "sqlite3.h". Without an override the
# compiler falls back to the system header (the macOS SDK one marks
# sqlite3_auto_extension deprecated, warning on every build) which can also
# drift from the amalgamation mattn/go-sqlite3 statically links. Compile
# against the bundled amalgamation's own header instead.
# Setting CGO_CFLAGS replaces Go's built-in default of "-O2 -g", so restate
# it explicitly or the SQLite amalgamation compiles unoptimized (2-3x slower
# queries, caught by the bench gate). Caller-provided flags stay last so
# they can still override.
SQLITE_INCLUDE_DIR := .sqlite-include

export CGO_CFLAGS := -O2 -g -I$(CURDIR)/$(SQLITE_INCLUDE_DIR) $(CGO_CFLAGS)

GOPATH_FIRST := $(shell go env GOPATH | cut -d: -f1)
AIR_BIN := $(shell if command -v air >/dev/null 2>&1; then command -v air; \
	elif [ -n "$$(go env GOBIN)" ] && [ -x "$$(go env GOBIN)/air" ]; then printf "%s" "$$(go env GOBIN)/air"; \
	elif [ -x "$(GOPATH_FIRST)/bin/air" ]; then printf "%s" "$(GOPATH_FIRST)/bin/air"; \
	fi)

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# README.md#shared-go-build-cache.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

.PHONY: build build-release homebrew install install-cjk-fts simple-fts frontend frontend-dev dev check-air air-install desktop-dev desktop-build desktop-macos-app desktop-macos-dmg desktop-windows-installer desktop-linux-appimage desktop-app docs-install docs-build docs-serve docs-check docs-screenshots docs-assets-branch docs-generated-assets-branch docs-deploy-staging docs-deploy test test-short test-api-version test-evalingest bench-backends bench-gate bench-gate-config bench-pg-usage test-postgres-tool-search test-postgres test-postgres-ci test-postgres-raw-sync-ci test-postgres-core-ci test-postgres-core-fast-ci test-postgres-core-heavy-ci test-s3 postgres-up postgres-down test-clickhouse test-clickhouse-ci clickhouse-up clickhouse-down e2e memory-e2e vet lint lint-ci lint-golangci lint-golangci-ci nilaway nilaway-golangci-build lint-tools tidy clean release release-darwin-arm64 release-darwin-amd64 release-linux-amd64 install-hooks ensure-embed-dir pricing-snapshot sqlite-vec-header dev-snapshot help

# Ensure go:embed has at least one file (no-op if frontend is built)
ensure-embed-dir:
	@mkdir -p internal/web/dist
	@test -f internal/web/dist/.keep \
		|| printf '%s\n' \
			'keep embed dir for generated frontend assets' \
			> internal/web/dist/.keep

# Copy the go-sqlite3 amalgamation header where CGO_CFLAGS points.
# Chained from pricing-snapshot so every Go-compiling target stages it
# without lengthening each prerequisite list.
sqlite-vec-header:
	@$(DOWNLOAD_RETRY) go mod download github.com/mattn/go-sqlite3
	@mkdir -p $(SQLITE_INCLUDE_DIR)
	@install -m 0644 \
		"$$(go list -m -f '{{.Dir}}' github.com/mattn/go-sqlite3)/sqlite3-binding.h" \
		$(SQLITE_INCLUDE_DIR)/sqlite3.h

# Restore the generated LiteLLM fallback snapshot from its artifact branch.
# Pinned ref, SHA256, and branch are compiled into the snapshot tool.
pricing-snapshot: sqlite-vec-header
	$(DOWNLOAD_RETRY) go run ./internal/pricing/cmd/litellm-snapshot -restore

# Build the binary (debug, with embedded pricing snapshot and frontend)
build: pricing-snapshot frontend
	CGO_ENABLED=1 go build -tags fts5 -ldflags="$(LDFLAGS)" -o agentsview ./cmd/agentsview
	@chmod +x agentsview

# Build with optimizations (release)
build-release: pricing-snapshot frontend
	CGO_ENABLED=1 go build -tags fts5 -ldflags="$(LDFLAGS_RELEASE)" -trimpath -o agentsview ./cmd/agentsview
	@chmod +x agentsview

# Homebrew build profile: the release build with cgo and
# DISTRIBUTION=homebrew, written to $(BINDIR)/agentsview.
homebrew: DISTRIBUTION := homebrew
homebrew: pricing-snapshot frontend
	CGO_ENABLED=1 go build -tags fts5 -ldflags="$(LDFLAGS_RELEASE)" -trimpath -buildvcs=false -o "$(BINDIR)/agentsview" ./cmd/agentsview

# Install to ~/.local/bin, $GOBIN, or $GOPATH/bin.
# Copy to a temp file in the destination directory, then rename into place.
# Rename is atomic and produces a fresh inode, so overwriting the binary while
# an old agentsview is still running does not leave the kernel validating exec
# against stale code-signature pages (which SIGKILLs the new process on macOS).
install: build-release
	@if [ -d "$(HOME)/.local/bin" ]; then \
		INSTALL_DIR="$(HOME)/.local/bin"; \
	else \
		INSTALL_DIR="$${GOBIN:-$$(go env GOBIN)}"; \
		if [ -z "$$INSTALL_DIR" ]; then \
			GOPATH_FIRST="$$(go env GOPATH | cut -d: -f1)"; \
			INSTALL_DIR="$$GOPATH_FIRST/bin"; \
		fi; \
		mkdir -p "$$INSTALL_DIR"; \
	fi; \
	echo "Installing to $$INSTALL_DIR/agentsview"; \
	tmp="$$(mktemp "$$INSTALL_DIR/agentsview.tmp.XXXXXX")" || exit $$?; \
	cleanup() { rm -f "$$tmp"; }; \
	trap cleanup EXIT HUP INT TERM; \
	cp agentsview "$$tmp" && chmod 755 "$$tmp" && mv -f "$$tmp" "$$INSTALL_DIR/agentsview"; \
	status=$$?; \
	trap - EXIT HUP INT TERM; \
	cleanup; \
	exit $$status

# Build the optional simple/cppjieba SQLite tokenizer sidecar from pinned
# upstream commits. It remains separate from the Go binary so SQLite can load
# the native extension on every supported platform.
simple-fts:
	bash scripts/build-simple-fts.sh dist/agentsview-simple

# Install the binary and its CJK-search sidecar in sibling bin/lib trees.
install-cjk-fts: install simple-fts
	@if [ -d "$(HOME)/.local/bin" ]; then \
		INSTALL_DIR="$(HOME)/.local/bin"; \
	else \
		INSTALL_DIR="$${GOBIN:-$$(go env GOBIN)}"; \
		if [ -z "$$INSTALL_DIR" ]; then \
			GOPATH_FIRST="$$(go env GOPATH | cut -d: -f1)"; \
			INSTALL_DIR="$$GOPATH_FIRST/bin"; \
		fi; \
	fi; \
	SIMPLE_DIR="$$(cd "$$INSTALL_DIR/.." && pwd)/lib/agentsview/simple"; \
	mkdir -p "$$SIMPLE_DIR/dict" "$$SIMPLE_DIR/licenses"; \
	for name in libsimple.so libsimple.dylib simple.dll; do \
		if [ -f "dist/agentsview-simple/$$name" ]; then \
			install -m 0755 "dist/agentsview-simple/$$name" "$$SIMPLE_DIR/$$name"; \
		fi; \
	done; \
	install -m 0644 dist/agentsview-simple/VERSIONS "$$SIMPLE_DIR/VERSIONS"; \
	for name in hmm_model.utf8 idf.utf8 jieba.dict.utf8 stop_words.utf8 user.dict.utf8; do \
		install -m 0644 "dist/agentsview-simple/dict/$$name" "$$SIMPLE_DIR/dict/$$name"; \
	done; \
	for name in simple-LICENSE cppjieba-LICENSE; do \
		install -m 0644 "dist/agentsview-simple/licenses/$$name" "$$SIMPLE_DIR/licenses/$$name"; \
	done; \
	echo "Installed CJK FTS sidecar to $$SIMPLE_DIR"

# Build frontend SPA and copy into embed directory
frontend:
	cd frontend && $(DOWNLOAD_RETRY) npm ci && npm run build
	rm -rf internal/web/dist
	cp -r frontend/dist internal/web/dist
	printf '%s\n' \
		'keep embed dir for generated frontend assets' \
		> internal/web/dist/.keep

# Run Vite+ dev server (use alongside `make dev`)
frontend-dev:
	cd frontend && npm run dev

# Build and run agentsview against a fresh snapshot of the prod SQLite DB.
# Prod DB is never written; sqlite3 .backup is WAL-safe even with prod running.
# Prod config.toml is NOT copied, so remote PG push is disabled in the snapshot.
# Overrides:
#   PROD_DATA_DIR  - source data dir (default: $$HOME/.agentsview)
#   SNAPSHOT_DIR   - destination dir (default: tmp/prod-snapshot)
#   RESNAPSHOT=0   - reuse existing snapshot instead of re-cloning
PROD_DATA_DIR ?= $(HOME)/.agentsview
SNAPSHOT_DIR ?= tmp/prod-snapshot
# Resolve SNAPSHOT_DIR so relative and absolute paths both work.
SNAPSHOT_ABS := $(abspath $(SNAPSHOT_DIR))

# Sentinel file written into a snapshot directory the first time
# we populate it. Subsequent runs require this marker before
# touching any contents, so pointing SNAPSHOT_DIR at an
# unrelated existing directory cannot accidentally delete
# someone's files. The previous version used rm -rf on the
# whole directory; that left dangerous edge cases (e.g.
# SNAPSHOT_DIR=tmp wiping unrelated tmp/ contents) even with a
# denylist, so we now only ever delete a small set of files we
# know we wrote.
SNAPSHOT_MARKER := .agentsview-snapshot

dev-snapshot: build
	@if [ ! -f "$(PROD_DATA_DIR)/sessions.db" ]; then \
		echo "error: prod sessions.db not found at $(PROD_DATA_DIR)/sessions.db" >&2; \
		exit 1; \
	fi
	@if [ -z "$(SNAPSHOT_ABS)" ]; then \
		echo "error: SNAPSHOT_DIR resolved to empty path" >&2; \
		exit 1; \
	fi
	@if [ -d "$(SNAPSHOT_ABS)" ] && [ ! -f "$(SNAPSHOT_ABS)/$(SNAPSHOT_MARKER)" ]; then \
		if [ -n "$$(ls -A "$(SNAPSHOT_ABS)" 2>/dev/null)" ]; then \
			echo "error: $(SNAPSHOT_ABS) is non-empty and missing the $(SNAPSHOT_MARKER) marker" >&2; \
			echo "       refusing to touch a directory we did not create" >&2; \
			echo "       remove the directory manually if you want to reuse this path" >&2; \
			exit 1; \
		fi; \
	fi
	@mkdir -p "$(SNAPSHOT_ABS)"
	@touch "$(SNAPSHOT_ABS)/$(SNAPSHOT_MARKER)"
	@if [ "$${RESNAPSHOT:-1}" = "1" ] || [ ! -f "$(SNAPSHOT_ABS)/sessions.db" ]; then \
		echo "Snapshotting $(PROD_DATA_DIR)/sessions.db -> $(SNAPSHOT_ABS)/sessions.db"; \
		for f in sessions.db sessions.db-wal sessions.db-shm \
		         config.toml config.json config.json.bak \
		         debug.log; do \
			rm -f "$(SNAPSHOT_ABS)/$$f"; \
		done; \
		sqlite3 "$(PROD_DATA_DIR)/sessions.db" \
			".backup $(SNAPSHOT_ABS)/sessions.db"; \
	else \
		echo "Reusing existing snapshot at $(SNAPSHOT_ABS)/sessions.db"; \
	fi
	AGENTSVIEW_DATA_DIR="$(SNAPSHOT_ABS)" ./agentsview serve --port 0

# Ensure air is installed for backend live reload
check-air:
	@if [ -z "$(AIR_BIN)" ]; then \
		echo "air not found. Install with: make air-install" >&2; \
		exit 1; \
	fi

# Install air for backend live reload
air-install:
	go install github.com/air-verse/air@latest

# Run Go server in dev mode with live reload (use with frontend-dev).
# Edits to .go files trigger a rebuild + restart via air.
dev: pricing-snapshot ensure-embed-dir check-air
	"$(AIR_BIN)" -c .air.toml -- $(ARGS)

# Run the Tauri desktop wrapper in development mode
desktop-dev:
	cd desktop && npm ci && npm run tauri:dev

# Build desktop app bundles via Tauri
desktop-build:
	cd desktop && npm ci && npm run tauri:build

# Build only the macOS .app bundle (skip DMG packaging).
# Skips updater artifact signing when TAURI_SIGNING_PRIVATE_KEY
# is not set so local builds succeed without release keys.
desktop-macos-app:
	cd desktop && npm ci && npm run tauri:build:macos-app \
		$(if $(TAURI_SIGNING_PRIVATE_KEY),,-- --config '{"bundle":{"createUpdaterArtifacts":false}}')
	mkdir -p $(DESKTOP_DIST_DIR)/macos
	rm -rf $(DESKTOP_DIST_DIR)/macos/AgentsView.app
	cp -R desktop/src-tauri/target/release/bundle/macos/AgentsView.app \
		$(DESKTOP_DIST_DIR)/macos/AgentsView.app
	@echo "macOS app bundle copied to $(DESKTOP_DIST_DIR)/macos/AgentsView.app"

# Build macOS DMG installer
desktop-macos-dmg:
	cd desktop && npm ci && npm run tauri:build:macos-dmg
	mkdir -p $(DESKTOP_DIST_DIR)/macos
	rm -f $(DESKTOP_DIST_DIR)/macos/*.dmg
	@dmg_count=$$(find desktop/src-tauri/target/release/bundle/dmg \
		-maxdepth 1 -type f -name '*.dmg' | wc -l | tr -d ' '); \
	if [ "$$dmg_count" -eq 0 ]; then \
		echo "error: no DMG installer found in bundle output" >&2; \
		exit 1; \
	fi; \
	find desktop/src-tauri/target/release/bundle/dmg \
		-maxdepth 1 -type f -name '*.dmg' \
		-exec cp {} $(DESKTOP_DIST_DIR)/macos/ \;; \
	echo "Copied $$dmg_count DMG installer(s) to $(DESKTOP_DIST_DIR)/macos/"

# Build Windows NSIS installer bundle (.exe)
# Run on Windows runner/host.
desktop-windows-installer:
	cd desktop && npm ci && npm run tauri:build:windows
	mkdir -p $(DESKTOP_DIST_DIR)/windows
	rm -f $(DESKTOP_DIST_DIR)/windows/*.exe
	@bundle_dir="desktop/src-tauri/target/release/bundle/nsis"; \
	target_triple="$${TAURI_ENV_TARGET_TRIPLE:-$${CARGO_BUILD_TARGET:-}}"; \
	if [ -z "$$target_triple" ] && command -v rustc >/dev/null 2>&1; then \
		host_triple=$$(rustc -vV | awk '/^host: /{print $$2}'); \
		if [ "$$host_triple" = "aarch64-pc-windows-msvc" ]; then \
			target_triple="$$host_triple"; \
		fi; \
	fi; \
	if [ -n "$$target_triple" ] && \
		[ -d "desktop/src-tauri/target/$$target_triple/release/bundle/nsis" ]; then \
		bundle_dir="desktop/src-tauri/target/$$target_triple/release/bundle/nsis"; \
	fi; \
	if [ ! -d "$$bundle_dir" ]; then \
		echo "error: Windows bundle output directory not found: $$bundle_dir" >&2; \
		exit 1; \
	fi; \
	exe_count=$$(find "$$bundle_dir" \
		-maxdepth 1 -type f -name '*.exe' | wc -l | tr -d ' '); \
	if [ "$$exe_count" -eq 0 ]; then \
		echo "error: no Windows installer (.exe) found in $$bundle_dir" >&2; \
		exit 1; \
	fi; \
	find "$$bundle_dir" \
		-maxdepth 1 -type f -name '*.exe' \
		-exec cp {} $(DESKTOP_DIST_DIR)/windows/ \;; \
	echo "Copied $$exe_count Windows installer(s) to $(DESKTOP_DIST_DIR)/windows/"

# Build Linux AppImage bundle
# Run on a Linux host.
desktop-linux-appimage:
	cd desktop && npm ci && npm run tauri:build:linux \
		$(if $(TAURI_SIGNING_PRIVATE_KEY),,-- --config '{"bundle":{"createUpdaterArtifacts":false}}')
	cd desktop && bash scripts/repair-appimage-diricon.sh \
		src-tauri/target/release/bundle/appimage/*.AppImage
	mkdir -p $(DESKTOP_DIST_DIR)/linux
	rm -f $(DESKTOP_DIST_DIR)/linux/*.AppImage
	@ai_count=$$(find desktop/src-tauri/target/release/bundle/appimage \
		-maxdepth 1 -type f -name '*.AppImage' | wc -l | tr -d ' '); \
	if [ "$$ai_count" -eq 0 ]; then \
		echo "error: no AppImage found in bundle output" >&2; \
		exit 1; \
	fi; \
	find desktop/src-tauri/target/release/bundle/appimage \
		-maxdepth 1 -type f -name '*.AppImage' \
		-exec cp {} $(DESKTOP_DIST_DIR)/linux/ \;; \
	echo "Copied $$ai_count AppImage(s) to $(DESKTOP_DIST_DIR)/linux/"

# Backward-compatible alias (macOS .app)
desktop-app: desktop-macos-app

# Keep local package/test-process fan-out bounded. A plain `go test ./...`
# otherwise defaults to GOMAXPROCS, which can launch a large number of fresh
# test binaries at once on a developer machine. Override with `GO_TEST_P=`
# when an operator intentionally wants the Go default.
GO_TEST_P ?= 4
GO_TEST_P_FLAG := $(if $(GO_TEST_P),-p $(GO_TEST_P),)

.PHONY: test-frontend
test-frontend:
	cd frontend && npm test -- $(TEST_ARGS)

# Run the cacheable unit/integration suite. The external-service lanes below
# intentionally retain `-count=1` because they require fresh state.
TEST_PACKAGES ?= ./...
test: pricing-snapshot ensure-embed-dir
ifeq ($(origin TEST_PACKAGES):$(origin TEST_ARGS),file:undefined)
	go test $(GO_TEST_P_FLAG) -tags "fts5" $(TEST_PACKAGES) -skip '^TestActiveAppendGrowth$$' -v
	go test -tags "fts5" ./cmd/perfsim -run '^TestActiveAppendGrowth$$' -v
else
	go test $(GO_TEST_P_FLAG) -tags "fts5" $(TEST_PACKAGES) $(TEST_ARGS) -v
endif

.PHONY: test-message-usage-counters
test-message-usage-counters: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db -run 'UsageCounter|^TestOpenLegacySchemasPreservesArchiveAndRequestsResync$$' -count=1

# Keep this focused target separate: `make test` also runs perfsim's
# unrelated TestActiveAppendGrowth case.
.PHONY: test-scoped-upgrade-startup
test-scoped-upgrade-startup: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db ./internal/server ./cmd/agentsview -run '^(TestArchiveResyncState|TestScopedUpgradePending|TestScopedUpgradeWaitsForAuthoritativeFullPass|TestScopedUpgradePendingAllowsReadCatchup|TestScopedUpgradeDiagnosticRejectsWriterHandoff|TestScopedUpgradeSessionSyncRejectsWriterHandoff|TestScopedUpgradeFreshnessStatusAndHeader|TestScopedUpgradeQueryErrorKeepsFreshnessWarning|TestLocalDailyUsageWarnsForScopedUpgrade|TestLocalSessionUsageRefreshesSubagentTranscripts|TestLocalSessionUsageStaleArchiveReturnsStoredUsage|TestServeLegacyImageTextAfterRestart|TestServeRestartServesSessionsBeforeStartupSync|TestServeSkipInitialSyncStillReparsesStaleArchive|TestSessionUsageResolvesMissingIDsBySyncStatus|TestSessionUsageWaitPendingFallback)$$' -count=1

.PHONY: test-tool-substring-upgrade
test-tool-substring-upgrade: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db -run '^(TestToolSubstringScopedUpgrade|TestToolSubstringPendingUpgradeRestart|TestToolSubstringUpgradePreparationRetry|TestToolSubstringUpgradeRepairRetriesAfterInterruptedSync|TestToolSubstringUpgradeUnaffectedSessions|TestCompleteScopedUpgradeWithoutPending)$$' -count=1

.PHONY: test-scoped-upgrade-frontend
test-scoped-upgrade-frontend:
	cd frontend && npm run check
	cd frontend && npm run test -- src/lib/components/layout/StatusBar.test.ts src/lib/stores/sync.test.ts

.PHONY: test-cursor-account-reporting
test-cursor-account-reporting: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db ./cmd/agentsview ./internal/cursorusage -run '^(TestCursorAccount|TestCursorSync|TestExportReportingCursorAccount|TestListDailyUsageUsers|TestFetchAllUsageEvents|TestListUsageEventsRejectsNonNumericUserID|TestAccountUsageAgentMigrationPreservesCursorRows|TestOpenReadOnlyDBRejectsStaleArchive)' -count=1

# Reproducible synthetic ingest, steady-state sync, and analytics measurements.
.PHONY: perf-sim
PERF_SIM_FLAGS ?=
perf-sim: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 go run -buildvcs=true -tags fts5 ./cmd/perfsim $(PERF_SIM_FLAGS)

# Check that the generated OpenAPI contract matches its API version record
test-api-version: pricing-snapshot ensure-embed-dir
	@base="$${API_VERSION_BASE:-}"; if [ -z "$$base" ]; then base=$$(git merge-base HEAD origin/main) || exit 1; fi; \
	API_VERSION_BASE="$$base" go test -tags "fts5" ./cmd/agentsview -run '^(TestAPIVersionContract|TestCheckAPIVersionContract|TestLoadAPIVersionRecords|TestOpenAPIProsePreservesSchemaValues|TestBaseAPIVersionRecords)$$' -v

# Run fast tests only
test-short: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./... -short

# CI test runner. Prints a compact log, writes go test JSON events to
# gotestsum/<suite>.json for the CI flake monitor, and reruns failed tests up
# to twice, recording the reruns in gotestsum/<suite>-reruns.txt.
# Usage: $(call gotestsum,<suite>,<packages>) <go test flags>
gotestsum = go tool gotestsum --format pkgname-and-test-fails --format-icons text \
	--jsonfile gotestsum/$(1).json --rerun-fails=2 \
	--rerun-fails-report gotestsum/$(1)-reruns.txt --packages "$(2)" --

# Run the quarantined eval-ingest endpoint tests under their build tag.
# Only internal/server contains evalingest-gated code; every other package is
# identical under the tag and already covered by the untagged run.
test-evalingest: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 $(call gotestsum,evalingest,./internal/server) \
		-tags "fts5,evalingest" -count=1

# Compare db.Store read-query performance across SQLite and PostgreSQL.
# Requires Docker because the PostgreSQL backend is started with testcontainers.
BENCH_BACKENDS_FLAGS ?= -bench . -run '^$$' -benchmem
BENCH_BACKENDS_SESSIONS ?= 1000
BENCH_BACKENDS_MESSAGES_PER_SESSION ?= 64
bench-backends: pricing-snapshot ensure-embed-dir
	AGENTSVIEW_BENCH_SESSIONS=$(BENCH_BACKENDS_SESSIONS) \
		AGENTSVIEW_BENCH_MESSAGES_PER_SESSION=$(BENCH_BACKENDS_MESSAGES_PER_SESSION) \
		CGO_ENABLED=1 go test -tags "fts5,benchdb" ./internal/backendbench $(BENCH_BACKENDS_FLAGS)

# Local hot-path benchmark comparison. Runs every benchmark in these packages
# (sync engine warm/cold/append, message write paths, usage
# aggregation, secret scanning, signal analysis). For a local comparison,
# run this target before and after a change, then compare the outputs with
# `go run ./cmd/benchgate -old old.txt -new new.txt`.
BENCH_GATE_PACKAGES ?= ./internal/sync ./internal/db ./internal/secrets \
	./internal/requestsign \
	./internal/signals ./internal/rawcheckpoint
# Count must stay >= 5: benchgate's time gate needs at least 5
# candidate samples for its significance test. Every -count run
# rebuilds each benchmark's fixture, so this is also the multiplier
# on the 100k-row seeds below.
BENCH_GATE_COUNT ?= 5
# Fixed iterations, not a duration: some gated benchmarks grow their
# fixture as they iterate, so baseline and candidate must run the
# same iteration count to measure identical workloads.
BENCH_GATE_TIME ?= 20x
# Benchmarks whose single iteration costs hundreds of milliseconds to
# seconds (100k-row usage and activity-report fixtures, cold-archive
# ingest) run in a second pass with fewer iterations. Their per-op
# ratios are stable at that scale, and at BENCH_GATE_TIME these few
# benchmarks were most of the gate's wall clock. The regex is matched
# against top-level benchmark names, so sub-benchmarks follow their
# parent; the cheap benchmarks keep the full iteration count because
# their millisecond-scale samples are what needs the averaging.
BENCH_GATE_HEAVY ?= GetDailyUsage|UsageRollup|SQLiteActivityReport|SyncAllColdArchive|ResyncBulk|CopyMixedLegacyPageOrphans|CopySessionMetadataPins
BENCH_GATE_HEAVY_TIME ?= 5x
bench-gate: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5" -run '^$$' \
		-bench . -skip '$(BENCH_GATE_HEAVY)' -benchmem \
		-count $(BENCH_GATE_COUNT) -benchtime $(BENCH_GATE_TIME) \
		-timeout 25m $(BENCH_GATE_PACKAGES)
	CGO_ENABLED=1 go test -tags "fts5" -run '^$$' \
		-bench '$(BENCH_GATE_HEAVY)' -benchmem \
		-count $(BENCH_GATE_COUNT) -benchtime $(BENCH_GATE_HEAVY_TIME) \
		-timeout 25m $(BENCH_GATE_PACKAGES)

# Prints the sample/iteration configuration in shell-evalable form.
# Pass these values to the baseline `make bench-gate` invocation so both
# sides measure identical workloads even when a change updates the defaults
# above (the package list intentionally stays per-side).
bench-gate-config:
	@echo "BENCH_GATE_COUNT=$(BENCH_GATE_COUNT) BENCH_GATE_TIME=$(BENCH_GATE_TIME)"
	@echo "BENCH_GATE_HEAVY='$(BENCH_GATE_HEAVY)' BENCH_GATE_HEAVY_TIME=$(BENCH_GATE_HEAVY_TIME)"

# Start test PostgreSQL container
postgres-up:
	docker compose -f docker-compose.test.yml up -d --wait

# Run opt-in PostgreSQL usage benchmarks against the pinned PG16 service.
# Indirection keeps make -n from executing the service wrapper.
.PHONY: bench-pg-usage-run test-postgres-tool-search-run test-postgres-run test-clickhouse-run
TEST_SERVICE_MAKE = $(MAKE)
bench-pg-usage: pricing-snapshot
	./scripts/test-lease.sh ./scripts/test-service-compose.sh postgres 5432 $(TEST_SERVICE_MAKE) bench-pg-usage-run

bench-pg-usage-run:
	CGO_ENABLED=1 go test -tags "fts5,pgtest" ./internal/postgres \
		-run '^$$' -bench 'BenchmarkPGUsage(Read|Refresh)' -benchmem -count=5

test-postgres-tool-search: pricing-snapshot
	./scripts/test-lease.sh ./scripts/test-service-compose.sh postgres 5432 $(TEST_SERVICE_MAKE) test-postgres-tool-search-run

test-postgres-tool-search-run: ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,pgtest" ./internal/postgres -run '^($(POSTGRES_TOOL_SEARCH_TESTS))$$' -count=1 -timeout=10m
	CGO_ENABLED=1 go test -tags "fts5,pgtest" ./cmd/agentsview -run '^TestPGToolSearchIndexCommand$$' -count=1 -timeout=10m

# Stop test PostgreSQL container
postgres-down:
	docker compose -f docker-compose.test.yml down

# Run PostgreSQL integration tests (starts postgres automatically)
test-postgres: pricing-snapshot
	./scripts/test-lease.sh ./scripts/test-service-compose.sh postgres 5432 $(TEST_SERVICE_MAKE) test-postgres-run

test-postgres-run: ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,pgtest" -v ./cmd/agentsview \
		-run 'TestHostedRuntimePreparation|TestHostedPricing|TestRawSync.*CleanUploads|TestPGServeKataHubConnection|TestRawSyncBackfill|TestRawProjectionDialogueRolloutRequeuesCompletedProductionVersion|TestHostedRuntimeHealthRequiresStatusToken|TestReplicaRecipeQueryWithoutConfig|TestReplicaServeWatchPublication|TestPGToolSearchIndexCommand' -count=1
	CGO_ENABLED=1 go test -p 1 -tags "fts5,pgtest" -v ./internal/postgres/... ./internal/activity/... -count=1 -timeout=20m
	CGO_ENABLED=1 go test -tags "fts5,pgtest" -v ./internal/service -run '^TestPlanUsageCountsParity$$' -count=1

# PostgreSQL integration tests for CI (postgres already running as service)
POSTGRES_TOOL_SEARCH_TESTS := TestPGToolSearch.*|TestPGSearchContentSubstringToolInput|TestPGSearchContentSubstringToolResult|TestPGSearchContentToolResultEvents|TestPGSearchContentToolResultDedup|TestPGSearchContentEmptyToolUseIDNotSuppressed|TestPGSearchContentSourcesSelector|TestPGContentSearchTrigramIndex|TestPGContentSearchTrigramIndexUpgrade|TestHostedReprovisionRestoresMigratedColumnsAndIndexes|TestHostedProvisioningKeepsTrigramInPublic
POSTGRES_CORE_HEAVY_TEST := TestRawProjectionProofLookupsStayBounded
test-postgres-ci:
	$(MAKE) -j1 test-postgres-raw-sync-ci test-postgres-core-ci

test-postgres-raw-sync-ci: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 $(call gotestsum,postgres-raw-sync,./cmd/agentsview) -tags "fts5,pgtest" \
		-run 'TestHostedRuntimePreparation|TestHostedPricing|TestRawSync.*CleanUploads|TestPGServeKataHubConnection|TestRawSyncBackfill|TestRawProjectionDialogueRolloutRequeuesCompletedProductionVersion|TestHostedRuntimeHealthRequiresStatusToken|TestReplicaRecipeQueryWithoutConfig|TestReplicaServeWatchPublication|TestPGToolSearchIndexCommand' -count=1

test-postgres-core-ci:
	$(MAKE) -j1 test-postgres-core-fast-ci test-postgres-core-heavy-ci

.PHONY: test-postgres-standby-ci
test-postgres-standby-ci: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,pgtest" ./internal/postgres -run '^TestUsageStandbyRetainsResults$$' -count=1 -timeout=5m

# Three processes split the internal/postgres tests and run them in parallel,
# each test in its own database. Activity runs afterward on the original database.
test-postgres-core-fast-ci: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 TEST_TAGS='fts5' bash scripts/test-postgres-shards.sh postgres-core-fast ./internal/postgres 3 '$(POSTGRES_CORE_HEAVY_TEST)' 20m
	CGO_ENABLED=1 $(call gotestsum,postgres-core-fast-activity,./internal/activity/...) -p 1 -tags "fts5,pgtest" -count=1 -timeout=20m
	CGO_ENABLED=1 $(call gotestsum,postgres-core-fast-service,./internal/service) -tags "fts5,pgtest" -run '^TestPlanUsageCountsParity$$' -count=1

test-postgres-core-heavy-ci: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,pgtest" ./internal/postgres/... -list '^$(POSTGRES_CORE_HEAVY_TEST)$$' | grep -Fx '$(POSTGRES_CORE_HEAVY_TEST)'
	CGO_ENABLED=1 $(call gotestsum,postgres-core-heavy,./internal/postgres/...) -tags "fts5,pgtest" -run '^$(POSTGRES_CORE_HEAVY_TEST)$$' -count=1 -timeout=20m

# Start test ClickHouse container (native 19000, HTTP 18123)
clickhouse-up:
	docker compose -f docker-compose.test.yml up -d --wait clickhouse

# Stop test ClickHouse container
clickhouse-down:
	docker compose -f docker-compose.test.yml down clickhouse

# Run ClickHouse integration tests (starts clickhouse automatically)
test-clickhouse: pricing-snapshot
	./scripts/test-lease.sh ./scripts/test-service-compose.sh clickhouse 9000 $(TEST_SERVICE_MAKE) test-clickhouse-run

test-clickhouse-run: ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,chtest" -v ./internal/clickhouse/... ./internal/activity/... -count=1 -timeout=20m
	CGO_ENABLED=1 go test -tags "fts5,chtest" -v ./internal/service -run '^TestPlanUsageCountsParity$$' -count=1

# The usage lane moves these reporting tests to the other integration job.
# The rest lane runs every test outside these prefixes.
CLICKHOUSE_LANE ?=
CLICKHOUSE_USAGE_TESTS := ^(TestPreparedUsage|TestUsageRollup|TestDailyUsage|TestUsagePairwise|TestUsageReadersSkipPairwiseEvidence|TestUsageSnapshotRanking)
ifeq ($(CLICKHOUSE_LANE),usage)
CLICKHOUSE_TEST_FILTER = -run '$(CLICKHOUSE_USAGE_TESTS)'
else ifeq ($(CLICKHOUSE_LANE),rest)
CLICKHOUSE_TEST_FILTER = -skip '$(CLICKHOUSE_USAGE_TESTS)'
endif

# ClickHouse integration tests for CI (clickhouse already running as service)
test-clickhouse-ci: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 $(call gotestsum,clickhouse,./internal/clickhouse/... ./internal/activity/...) -tags "fts5,chtest" $(CLICKHOUSE_TEST_FILTER) -count=1 -timeout=20m
ifneq ($(CLICKHOUSE_LANE),usage)
	CGO_ENABLED=1 $(call gotestsum,clickhouse-service,./internal/service) -tags "fts5,chtest" -run '^TestPlanUsageCountsParity$$' -count=1
endif

# S3 discovery integration tests. testcontainers starts and tears down a
# rustfs (S3-compatible) container automatically, so only a working Docker
# daemon is required.
test-s3: pricing-snapshot ensure-embed-dir
	CGO_ENABLED=1 go test -tags "fts5,s3test" -v ./internal/sync/... -run TestS3 -count=1

# Local E2E builds enable the mapping workspace. Prebuilt servers must opt in
# because their embedded frontend may not include the workspace yet.
PROJECT_MAPPING_WORKSPACE_E2E_ENABLED ?= $(if $(E2E_PREBUILT_SERVER),,true)

# Run Playwright E2E tests
e2e:
	cd frontend && \
		PROJECT_MAPPING_WORKSPACE_E2E_ENABLED="$(PROJECT_MAPPING_WORKSPACE_E2E_ENABLED)" \
		npx playwright test $(E2E_ARGS)

# Run the opt-in native-client conversation-memory release gate. This uses the
# caller's authenticated Claude Code and Codex installations and writes traces
# only under an ignored .test-data-memory-e2e-* directory.
MEMORY_E2E_ARGS ?=
memory-e2e: pricing-snapshot ensure-embed-dir
	go run ./scripts/memory-e2e --live $(MEMORY_E2E_ARGS)

# Vet
vet: pricing-snapshot ensure-embed-dir
	go vet -tags fts5 ./...
	go vet -tags "fts5" ./...

# Lint Go code and auto-fix where possible (local development)
lint: lint-config-check lint-sql lint-golangci nilaway

# Run golangci-lint with auto-fixes for local development.
lint-golangci: pricing-snapshot ensure-embed-dir nilaway-golangci-build
	@if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint not found. Install with: make lint-tools" >&2; \
		exit 1; \
	fi
	$(CUSTOM_GCL) run --fix ./...

# Lint Go code without fixing (for CI)
lint-ci: lint-config-check lint-sql lint-golangci-ci nilaway

# Run golangci-lint without auto-fixes for CI.
lint-golangci-ci: pricing-snapshot ensure-embed-dir nilaway-golangci-build
	@if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint not found. Install with: make lint-tools" >&2; \
		exit 1; \
	fi
	$(CUSTOM_GCL) run ./...

.PHONY: lint-config-check lint-sql lint-huma
lint-sql:
	$(KIT_TOOL) kennlint sql internal/db/schema.sql

lint-config-check:
	$(KIT_TOOL) kennlint config -check

# Check the Huma API contract without rewriting files.
lint-huma: pricing-snapshot ensure-embed-dir
	$(KIT_TOOL) huma-check -fix=false ./...

# Build a custom golangci-lint binary with the kit and NilAway module plugins.
# Strip every repo-local Git env var (GIT_DIR, GIT_INDEX_FILE,
# GIT_CONFIG_PARAMETERS, etc.) and disable VCS stamping so the inner
# `git clone` and `go build` don't inherit the parent repo's state.
# When `make nilaway` runs from a pre-commit hook, git exports those
# vars pointing at the parent repo, which makes the clone and the
# VCS-stamped build fail with exit 128. The list comes from
# `git rev-parse --local-env-vars` so it tracks whatever Git considers
# repo-local at runtime. An existing binary is reused while it is newer than
# .custom-gcl.yml, which pins its plugins, and reports GOLANGCI_LINT_VERSION.
nilaway-golangci-build:
	@if [ -x "$(CUSTOM_GCL)$(GOEXE)" ] && [ "$(CUSTOM_GCL)$(GOEXE)" -nt .custom-gcl.yml ]; then case "$$($(CUSTOM_GCL) version --short 2>/dev/null)" in "$(GOLANGCI_LINT_VERSION)"-custom-gcl-*) exit 0;; esac; fi; \
	if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint not found. Install with: make lint-tools" >&2; \
		exit 1; \
	fi; \
	unset_args=$$(git rev-parse --local-env-vars 2>/dev/null | sed 's/^/-u /' | tr '\n' ' '); \
	env $$unset_args GOFLAGS=-buildvcs=false \
		golangci-lint custom --version "$(GOLANGCI_LINT_VERSION)" --name custom-gcl

# Run NilAway through the custom golangci-lint module plugin.
#
# NilAway is run once per package instead of once over ./... because a single
# whole-module run blows up memory. Each invocation therefore keeps its own
# tight caps (GOMAXPROCS=1, GOGC=10, GOMEMLIMIT=512MiB). Those caps are
# per-process, so the ~45 invocations can safely overlap: NILAWAY_JOBS of them
# run at a time, bounding peak usage at roughly NILAWAY_JOBS x GOMEMLIMIT.
# Concurrent invocations share one GOLANGCI_LINT_CACHE, so they need
# --allow-parallel-runners; without it golangci-lint's start-up file lock makes
# every overlapping run fail with "parallel golangci-lint is running".
#
# Each invocation writes its output to its own scratch file, which the parent
# prints in package order once the run finishes. Writing straight to stdout
# would interleave one package's findings with another's as soon as a report
# exceeded the pipe's atomic-write size. NILAWAY_JOBS must be a positive
# integer: `xargs -P 0` means "unlimited" and would remove the memory bound
# this whole arrangement depends on.
#
# The case pattern inside the package-list $(...) keeps its leading "(":
# macOS /bin/sh is bash 3.2, which otherwise reads the pattern's ")" as the
# end of the command substitution and fails with a syntax error.
NILAWAY_JOBS ?= 4

# Compile exports once before the workers apply their CPU and memory limits.
nilaway: pricing-snapshot ensure-embed-dir nilaway-golangci-build
	@set -e; \
	case "$(NILAWAY_JOBS)" in \
		''|*[!0-9]*) \
			echo "nilaway: NILAWAY_JOBS must be a positive integer (got '$(NILAWAY_JOBS)')" >&2; \
			exit 1;; \
	esac; \
	njobs=$$(( $(NILAWAY_JOBS) + 0 )); \
	if [ "$$njobs" -lt 1 ]; then \
		echo "nilaway: NILAWAY_JOBS must be at least 1 (got '$(NILAWAY_JOBS)')" >&2; \
		exit 1; \
	fi; \
	root=$$(pwd); \
	dirs=$$(go list -export -f '{{.Dir}}' ./...); \
	pkgs=$$(for dir in $$dirs; do \
		case "$${dir#$$root/}" in \
			(node_modules/*|*/node_modules/*) continue ;; \
		esac; \
		if [ "$$dir" = "$$root" ]; then \
			printf '%s\n' "."; \
		else \
			printf '%s\n' "./$${dir#$$root/}"; \
		fi; \
	done); \
	if [ -z "$$pkgs" ]; then echo "nilaway: no packages to lint" >&2; exit 1; fi; \
	NILAWAY_OUT_DIR=$$(mktemp -d); \
	export NILAWAY_OUT_DIR; \
	trap 'rm -f "$$NILAWAY_OUT_DIR"/*; rmdir "$$NILAWAY_OUT_DIR"' EXIT HUP INT TERM; \
	set +e; \
	printf '%s\n' "$$pkgs" | awk '{ printf "%d:%s\n", NR, $$0 }' | tr '\n' '\0' \
		| xargs -0 -n 1 -P "$$njobs" sh -c ' \
		n=$${1%%:*}; \
		pkg=$${1#*:}; \
		cmd="$(CUSTOM_GCL) run --allow-parallel-runners --config .golangci.nilaway.yml $$pkg"; \
		out=$$(GOMAXPROCS=$${GOMAXPROCS:-1} GOGC=$${GOGC:-10} GOMEMLIMIT=$${GOMEMLIMIT:-512MiB} \
			$(CUSTOM_GCL) run --allow-parallel-runners \
				--config .golangci.nilaway.yml "$$pkg" 2>&1); \
		status=$$?; \
		{ printf "%s\n" "$$cmd"; \
		  if [ -n "$$out" ]; then printf "%s\n" "$$out"; fi; \
		} > "$$NILAWAY_OUT_DIR/$$n"; \
		exit $$status' sh; \
	rc=$$?; \
	set -e; \
	ls "$$NILAWAY_OUT_DIR" | sort -n | while IFS= read -r n; do \
		cat "$$NILAWAY_OUT_DIR/$$n"; \
	done; \
	exit $$rc

# Install pinned local lint tools.
lint-tools:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

# Tidy dependencies
tidy: pricing-snapshot
	go mod tidy

# Clean build artifacts
clean:
	rm -f agentsview agentsv
	rm -f $(PRICING_SNAPSHOT_FILE)
	rm -rf internal/web/dist dist/ tmp/ $(SQLITE_INCLUDE_DIR)
	mkdir -p internal/web/dist
	printf '%s\n' \
		'keep embed dir for generated frontend assets' \
		> internal/web/dist/.keep

docs-install:
	cd docs && uv sync --frozen --no-dev

docs-build:
	cd docs && uv run --frozen bash ./vercel-build.sh

docs-serve:
	cd docs && bash assets/hydrate-assets.sh && uv run bash ./zensical-docs.sh serve

docs-preview:
	python3 -m http.server 8000 --directory docs/site

docs-check:
	bash scripts/check-docs.sh

# With DOCS_SCREENSHOTS_OUTPUT and DOCS_SCREENSHOTS_CORPUS set, capture this
# commit and write the docs-generated-assets tree and website preview there.
docs-screenshots:
ifdef DOCS_SCREENSHOTS_OUTPUT
	bash docs/screenshots/capture-commit.sh
else
	bash docs/screenshots/run.sh
endif

docs-assets-branch:
	bash docs/assets/update-static-assets-branch.sh

docs-generated-assets-branch:
	bash docs/screenshots/update-generated-assets-branch.sh --source "$(CAPTURE_ASSETS)"

docs-deploy-staging:
	vercel deploy docs

docs-deploy:
	vercel deploy docs --prod

# Build release binary for current platform (CGO required for sqlite3)
release: pricing-snapshot frontend
	mkdir -p dist
	CGO_ENABLED=1 go build -tags fts5 \
		-ldflags="$(LDFLAGS_RELEASE)" -trimpath \
		-o dist/agentsview-$$(go env GOOS)-$$(go env GOARCH) ./cmd/agentsview

# Cross-compile targets (require CC set to target cross-compiler)
release-darwin-arm64: pricing-snapshot frontend
	mkdir -p dist
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=1 go build -tags fts5 \
		-ldflags="$(LDFLAGS_RELEASE)" -trimpath \
		-o dist/agentsview-darwin-arm64 ./cmd/agentsview

release-darwin-amd64: pricing-snapshot frontend
	mkdir -p dist
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=1 go build -tags fts5 \
		-ldflags="$(LDFLAGS_RELEASE)" -trimpath \
		-o dist/agentsview-darwin-amd64 ./cmd/agentsview

release-linux-amd64: pricing-snapshot frontend
	mkdir -p dist
	GOOS=linux GOARCH=amd64 CGO_ENABLED=1 go build -tags fts5 \
		-ldflags="$(LDFLAGS_RELEASE)" -trimpath \
		-o dist/agentsview-linux-amd64 ./cmd/agentsview

# Install pre-commit and pre-push hooks via prek
install-hooks:
	@if ! command -v prek >/dev/null 2>&1; then \
		echo "prek not found. Install with: brew install prek" >&2; \
		exit 1; \
	fi
	prek install -f

# Show help
help:
	@echo "agentsview build targets:"
	@echo ""
	@echo "  build          - Build with embedded frontend"
	@echo "  build-release  - Release build (optimized, stripped)"
	@echo "  homebrew       - Release build for Homebrew (BINDIR=dir, DISTRIBUTION=homebrew)"
	@echo "  pricing-snapshot - Restore LiteLLM snapshot from artifact branch"
	@echo "  install        - Build and install to ~/.local/bin or GOPATH"
	@echo "  install-cjk-fts - Install agentsview with the optional CJK FTS sidecar"
	@echo "  simple-fts     - Build the pinned simple/cppjieba SQLite extension"
	@echo ""
	@echo "  dev            - Run Go server with live reload via air (use with frontend-dev)"
	@echo "  dev-snapshot   - Run agentsview against a fresh snapshot of prod sessions.db"
	@echo "  air-install    - Install air for backend live reload"
	@echo "  frontend       - Build frontend SPA"
	@echo "  frontend-dev   - Run Vite+ dev server"
	@echo "  desktop-dev    - Run Tauri desktop wrapper in dev mode"
	@echo "  desktop-build  - Build Tauri desktop app bundles"
	@echo "  desktop-macos-app - Build macOS .app bundle only"
	@echo "  desktop-macos-dmg - Build macOS DMG installer"
	@echo "  desktop-windows-installer - Build Windows NSIS installer"
	@echo "  desktop-linux-appimage - Build Linux AppImage"
	@echo "  desktop-app    - Alias for desktop-macos-app"
	@echo ""
	@echo "  test           - Run all tests"
	@echo "  test-short     - Run fast tests only"
	@echo "  bench-backends - Benchmark SQLite and PostgreSQL stores"
	@echo "  bench-pg-usage - Run opt-in PostgreSQL usage benchmarks against PG16"
	@echo "  bench-gate     - Run hot-path benchmarks for local comparison"
	@echo "  test-postgres-tool-search - Run PostgreSQL tool search tests"
	@echo "  test-postgres  - Run PostgreSQL integration tests"
	@echo "  test-clickhouse - Run ClickHouse integration tests"
	@echo "  test-s3        - Run S3 discovery integration tests (Docker)"
	@echo "  postgres-up    - Start test PostgreSQL container"
	@echo "  postgres-down  - Stop test PostgreSQL container"
	@echo "  clickhouse-up  - Start test ClickHouse container"
	@echo "  clickhouse-down - Stop test ClickHouse container"
	@echo "  e2e            - Run Playwright E2E tests"
	@echo "  memory-e2e     - Run opt-in Claude Code and Codex memory recall gate"
	@echo "  vet            - Run go vet"
	@echo "  lint           - Run golangci-lint and NilAway (auto-fix golangci issues)"
	@echo "  lint-ci        - Run golangci-lint and NilAway (no fix, for CI)"
	@echo "  lint-golangci  - Run golangci-lint with auto-fix"
	@echo "  nilaway        - Run NilAway through custom golangci-lint"
	@echo "  lint-tools     - Install pinned lint tools"
	@echo "  tidy           - Tidy go.mod"
	@echo ""
	@echo "  release        - Release build for current platform"
	@echo "  clean          - Remove build artifacts"
	@echo "  install-hooks  - Install pre-commit and pre-push git hooks"

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify

.PHONY: lint-workflow-retries
lint-workflow-retries:
	GOOS= GOARCH= $(KIT_TOOL) kennlint workflow-retries

.PHONY: test-scoped-upgrade-reads test-scoped-upgrade-read-cmd test-scoped-upgrade-read-server
SCOPED_UPGRADE_READ_TESTS ?= ^(TestExportSessionsUpgradesRecordedRepositoryColumn|TestExportConversationsPagesBodiesAndCorrections|TestExportConversationSchemaIsRequiredOnlyForConversations|TestExportReportingRunsWhileWriteOwnerLockHeld|TestOfflineReportsWarnForPendingScopedUpgrade|TestLocalDailyUsageWarnsForScopedUpgrade|TestLocalSessionUsageStaleArchiveReturnsStoredUsage|TestOpenReadOnlyDBRejectsStaleArchive|TestOpenReadOnlyDBRejectsUnpromotedOrNewerArchive|TestScopedUpgradeInitializesConversationBeforeHandoff|TestFullRebuildSkipsConversationPreparation|TestSessionExportPendingScopedUpgrade|TestScopedUpgradeStandaloneWorkerPreparesConversation|TestScopedPreparationFailurePreventsStartupFallback|TestConversationExportRetriesPendingProjection)$$
test-scoped-upgrade-read-cmd: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./cmd/agentsview -run '$(SCOPED_UPGRADE_READ_TESTS)' -count=1

SCOPED_UPGRADE_SERVER_TESTS ?= ^(TestInitializeConversationExport(BuildsProjectionOnce|PublishesColdBatch)|TestChangeStream(CompletesPendingProjection|InitializesAColdArchive|ResumesAfterCursorWithoutRepeats))$$
test-scoped-upgrade-read-server: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/server -run '$(SCOPED_UPGRADE_SERVER_TESTS)' -count=1

test-scoped-upgrade-reads: test-scoped-upgrade-read-cmd test-scoped-upgrade-deferred test-scoped-upgrade-read-server
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db -run '^(TestConversationProjectionPublishesAndResumesBatches|TestConversationExportStaysColdUntilFirstExport)$$' -count=1

.PHONY: test-scoped-upgrade-deferred
test-scoped-upgrade-deferred: pricing-snapshot ensure-embed-dir
	@dir=$$(mktemp -d); trap 'find "$$dir" -depth -delete' EXIT; \
		go build -tags fts5 -o "$$dir/agentsview" ./cmd/agentsview && \
		AGENTSVIEW_SCOPED_TEST_BINARY="$$dir/agentsview" go test $(GO_TEST_P_FLAG) -tags fts5 ./cmd/agentsview -run '^TestDeferredProjectionFailureAndRetry$$' -count=1

.PHONY: bench-scoped-conversation-projection
bench-scoped-conversation-projection: pricing-snapshot ensure-embed-dir
	go test $(GO_TEST_P_FLAG) -tags "fts5" ./internal/db -run '^$$' -bench '^BenchmarkScopedConversationProjection$$' -benchtime=1x -count=1
