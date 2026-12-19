# Makefile for statefs — embeddable tiered (local + S3) Parquet storage engine.
# Standard SDK targets (build/test/lint/cover); the bench-* targets are
# statefs-specific and load AWS credentials from .env.dev automatically.

SHELL := /bin/bash

# Module name
MODULE := github.com/quantumwake/statefs

# Benchmark/integration config
ENV_FILE := .env.dev
RESULTS_DIR := bench-results
TIMESTAMP := $(shell date +%Y%m%dT%H%M%S)

# .env.dev is a shell-style dotenv file (AWS creds for the bench targets), NOT a
# Makefile fragment — so it is sourced inside the bench recipes (LOAD_ENV) rather
# than `include`d, which would break every target on the file's shell syntax.
LOAD_ENV := set -a; [ -f $(ENV_FILE) ] && . ./$(ENV_FILE); set +a;

.PHONY: build-all test-all vet-all build-cluster test-cluster test-cluster-pg \
        test test-coverage coverage coverage-unit coverage-integration test-wal test-race test-replication test-stats test-python lint fmt vet build clean \
        version version-minor version-major demo-replication demo-replication-plain \
        demo-play demo-heavy demo-heavy-heavy demo-max demo-flappy demo-blackout demo-calm demo-cluster \
        bench-all bench-stress bench-million bench-clean perftest perftest-s3 help \
        ci ci-build ci-watch bench-index smoke-index

# ── Local install ─────────────────────────────────────────────────────────────
# The whole stack on a local kind cluster, then a check that it works:
#
#   make install              # = make up, then make check
#   make install PORT=8480    # when port 80 is taken (remembered afterwards)
#   make down                 # delete the cluster and its .statefs/ state
#
# Or one step at a time, in this order (each is safe to re-run):
#   make install-cluster install-images install-chart install-tenant check
# install-chart is one helm release, deploy/charts/statefs (values-kind.yaml);
# install-s3, -idp, -directory and -members run it and restart that part.
#
# These wrap deploy/kind/*.sh, which never read or change your default kube
# context: the cluster's kubeconfig lives in .statefs/<name>/kubeconfig.
# NAME=<name> runs a second demo beside the first.
.DEFAULT_GOAL := build-all
DEMO_NAME := $(or $(NAME),$(STATEFS_DEMO_NAME),statefs-demo)
DEMO_ENV := STATEFS_DEMO_NAME=$(DEMO_NAME) $(if $(PORT),STATEFS_DEMO_PORT=$(PORT))
DEMO_KUBECONFIG := .statefs/$(DEMO_NAME)/kubeconfig

DEMO_STEPS := cluster images chart tenant s3 idp directory members

.PHONY: install up check down status show e2e-accounts-kind e2e-trash-kind $(addprefix install-,$(DEMO_STEPS))

install: ## Bring the whole stack up on kind, prove it works, then show what to run next
	$(DEMO_ENV) STATEFS_DEMO_NEXT_STEPS=no deploy/kind/up.sh
	$(DEMO_ENV) deploy/kind/check.sh
	@$(DEMO_ENV) deploy/kind/next-steps.sh

up: ## Create or update the kind demo (safe to re-run)
	$(DEMO_ENV) deploy/kind/up.sh

$(addprefix install-,$(DEMO_STEPS)): install-%: ## One step of make up: cluster, images, chart or tenant (s3, idp, directory, members: the chart, then restart that part)
	$(DEMO_ENV) deploy/kind/up.sh $*

check: ## Sign in, append, read back and run SQL against the demo; then sign in with SSO
	$(DEMO_ENV) deploy/kind/check.sh

# Accounts on the kind demo with the MOCK identity provider only
# (no real provider): sign-up, the account, organizations, person
# invitations, tenant walls, the quota and the device sign-in, one PASS or
# FAIL line per step (deploy/kind/accounts_check.py). Build the demo from
# this checkout first: make install NAME=... PORT=...
e2e-accounts-kind: ## Drive accounts end to end on the kind demo with the mock IdP (no real provider)
	@test -f .statefs/$(DEMO_NAME)/port || { echo "no demo named $(DEMO_NAME) here; run: make install NAME=$(DEMO_NAME)"; exit 2; }
	python3 -I deploy/kind/accounts_check.py .statefs/$(DEMO_NAME) $$(cat .statefs/$(DEMO_NAME)/port)

# The namespace trash on the kind demo: delete (writes refused on the
# members, hidden, the owner still reads, a grantee does not), restore,
# then delete and purge now (deploy/kind/trash_check.py). Needs the demo's
# Python client (make check makes it). Build the demo from this checkout
# first: make install NAME=... PORT=...
e2e-trash-kind: ## Drive the namespace trash end to end on the kind demo (delete, restore, purge now)
	@test -x .statefs/$(DEMO_NAME)/venv/bin/python || { echo "no demo client for $(DEMO_NAME) here; run: make install NAME=$(DEMO_NAME)"; exit 2; }
	.statefs/$(DEMO_NAME)/venv/bin/python -I deploy/kind/trash_check.py .statefs/$(DEMO_NAME) $$(cat .statefs/$(DEMO_NAME)/port)

down: ## Delete the demo's kind cluster and its state
	$(DEMO_ENV) deploy/kind/down.sh

status: ## The demo's pods
	@[ -f $(DEMO_KUBECONFIG) ] || { echo "no demo named $(DEMO_NAME); run make install" >&2; exit 1; }
	kubectl --kubeconfig $(DEMO_KUBECONFIG) get pods -A

# PASSWORDS=1 adds --show-passwords: the local development passwords, read
# from the cluster. show.sh refuses it unless the cluster is a local kind demo.
show: ## The demo's cluster, URLs, configuration and credentials (PASSWORDS=1 shows the passwords; local kind only)
	@$(DEMO_ENV) deploy/kind/show.sh $(if $(filter 1 yes true,$(PASSWORDS)),--show-passwords)

# The mock identity provider with its admin page (/admin, -dev-admin),
# for a run outside kind: docs/guides/local-dev-idp.md. Needs Node.
.PHONY: devidp
devidp: ## Build bin/statefs-localdev-idp with its admin page (needs Node and npm)
	cd cmd/statefs-localdev-idp/adminui && npm ci --no-audit --no-fund && npm test && npm run build
	go build -tags adminui -o bin/statefs-localdev-idp ./cmd/statefs-localdev-idp

# ── Monorepo orchestration ────────────────────────────────────────────────────
# Modules: . (pure engine) · coord · replication · stats · cluster · node · cli · query · demos · examples/go
MODULES := . coord replication stats cluster node cli query demos examples/go

# Build every module in the workspace.
build-all:
	@for m in $(MODULES); do echo "== build $$m"; \
		if [ $$m = demos ]; then (cd $$m && mkdir -p bin && go build -o bin/ ./...) || exit 1; \
		else (cd $$m && go build ./...) || exit 1; fi; done

# Test every module (PG-backed cluster store tests skip without a reachable
# postgres — use test-cluster-pg for those).
test-all:
	@for m in $(MODULES); do echo "== test $$m"; (cd $$m && go test ./...) || exit 1; done

# Vet every module.
vet-all:
	@for m in $(MODULES); do echo "== vet $$m"; (cd $$m && go vet ./...) || exit 1; done

# Cluster module individually (see cluster/Makefile for docker/e2e targets).
build-cluster:
	cd cluster && go build ./...

test-cluster:
	cd cluster && go test ./...

# The LIVE proof that node.Node is the whole story: every member is just an
# engine + a node.Node (no hand-rolled leadership code left in the demo).
# Three acts — switchover (zero loss), blackout -> reaper failover, then
# JOIN FROM SCRATCH (empty engine, bootstrap, catch up, promotable again) —
# then a final verification reconciled against the publish log. Runs 60s by
# default; extend with e.g. `make demo-cluster RUN=5m`. Game keys: 1-N
# kill/rejoin a member, f switchover, q quit.
# Needs the compose postgres: cd cluster && docker compose up -d postgres
demo-cluster:
	cd demos && go run ./cluster-demo $(if $(RUN),-run $(RUN),)

# Cluster store tests against the compose postgres (starts it if needed).
test-cluster-pg:
	cd cluster && docker compose up -d postgres && sleep 3 && go test ./pkg/postgres/ -v

# Run tests (pure Go — statefs uses modernc.org/sqlite + parquet-go, no CGO)
test:
	go test ./... -v

# Active-segment WAL (RFC-0001) tests, with the race detector.
test-wal:
	go test -race -run 'TestWAL|Codec|Replay|Encode|Decode|RoundTrip|Torn|Fidelity' ./pkg/wal/ ./pkg/engine/ -v

# Whole suite under the race detector.
test-race:
	go test -race ./...

# Replication (P3) feed server/client tests: churn over gRPC, term fencing,
# bootstrap signal — with the race detector.
test-replication:
	cd replication && go test -race ./... -v
	cd coord && go test -race ./... -v

# Per-component stats endpoints (gRPC + HTTP faces, capture toggle).
test-stats:
	cd stats && go test -race ./... -v

# The Python client (clients/python, package statefs_client) — stdlib
# http.server stub cluster, no network. Installs into whatever Python/venv
# is already active; CI matrixes this across the versions pyproject.toml
# declares support for (.github/workflows/ci.yml, test-python).
test-python:
	cd clients/python && pip install -e ".[pandas,keypair]" pytest && pytest tests/ -v

# Live replication visualization: primary + N replicas (each with its own
# outage cadence) over real gRPC, every component serving its own /stats +
# /metrics endpoints (HTTP + gRPC) that the ASCII dashboard consumes.
# Tunables: RATE (rows/s), PRODUCE (duration), STATS (true|false),
# REPLICAS (comma-separated up/down/cycles cadences — one per replica).
#   make demo-replication REPLICAS=3s/2s/3,2s/20s/1,5s/8s/2 PRODUCE=30s
RATE     ?= 2000
PRODUCE  ?= 14s
STATS    ?= true
REPLICAS ?= 3s/2s/2,2s/6s/1

# Knobs forwarded ONLY when given on the make command line — so preset values
# keep authority unless you explicitly override them. All demo targets accept:
#   RATE= PRODUCE= STATS= REPLICAS= SYNC= SYNC_INTERVAL= SHIP_BATCH=
#   ROWS_PER_FILE= MAX_LAG= SLOWDOWN_LAG= VALVE= NAMESPACES=
#   NS_RAMP= (namespace step-ladder) CSV= PLAIN=true SILENT=true
#   make demo-max SYNC=rotate RATE=0 PRODUCE=8s
#   make demo-max SILENT=true NS_RAMP=5s NAMESPACES=32 CSV=run.csv
#   make demo-heavy REPLICAS=0s/0s/0,2s/10s/1 MAX_LAG=5000 VALVE=1
DEMO_OVERRIDES :=
ifeq ($(origin RATE),command line)
DEMO_OVERRIDES += -rate $(RATE)
endif
ifeq ($(origin PRODUCE),command line)
DEMO_OVERRIDES += -produce $(PRODUCE)
endif
ifeq ($(origin STATS),command line)
DEMO_OVERRIDES += -stats=$(STATS)
endif
ifeq ($(origin REPLICAS),command line)
DEMO_OVERRIDES += -replicas "$(REPLICAS)"
endif
ifeq ($(origin SYNC),command line)
DEMO_OVERRIDES += -sync $(SYNC)
endif
ifeq ($(origin SYNC_INTERVAL),command line)
DEMO_OVERRIDES += -sync-interval $(SYNC_INTERVAL)
endif
ifeq ($(origin SHIP_BATCH),command line)
DEMO_OVERRIDES += -ship-batch $(SHIP_BATCH)
endif
ifeq ($(origin ROWS_PER_FILE),command line)
DEMO_OVERRIDES += -rows-per-file $(ROWS_PER_FILE)
endif
ifeq ($(origin MAX_LAG),command line)
DEMO_OVERRIDES += -max-lag $(MAX_LAG)
endif
ifeq ($(origin SLOWDOWN_LAG),command line)
DEMO_OVERRIDES += -slowdown-lag $(SLOWDOWN_LAG)
endif
ifeq ($(origin VALVE),command line)
DEMO_OVERRIDES += -valve $(VALVE)
endif
ifeq ($(origin NAMESPACES),command line)
DEMO_OVERRIDES += -namespaces $(NAMESPACES)
endif
ifeq ($(origin CSV),command line)
DEMO_OVERRIDES += -csv $(CSV)
endif
ifeq ($(origin NS_RAMP),command line)
DEMO_OVERRIDES += -ns-ramp $(NS_RAMP)
endif
ifeq ($(origin PLAIN),command line)
DEMO_OVERRIDES += -plain=$(PLAIN)
endif
ifeq ($(origin SILENT),command line)
DEMO_OVERRIDES += -silent=$(SILENT)
endif

demo-replication:
	cd demos && go run ./replication-demo -rate $(RATE) -produce $(PRODUCE) -stats=$(STATS) -replicas "$(REPLICAS)" $(DEMO_OVERRIDES)

# Same, but appends frames instead of ANSI redraw (log/CI friendly).
demo-replication-plain:
	cd demos && go run ./replication-demo -plain -rate $(RATE) -produce $(PRODUCE) -stats=$(STATS) -replicas "$(REPLICAS)" $(DEMO_OVERRIDES)

# Precanned scenarios (see cmd/replication-demo/main.go presets):
#   demo-play        THE GAME: 4 replicas, no auto outages - kill/revive with keys 1-4, q finishes
#   demo-heavy       20k rows/s, 4 replicas, mixed outages incl. a 12s blackout
#   demo-heavy-heavy 20k rows/s, 8 replicas - 2 always active, 6 churning incl. long blackouts
#   demo-max         UNCAPPED, interval fsync, 32 namespaces, 3 always-active replicas - find the ceiling
#   demo-flappy      3k rows/s, 3 replicas flapping constantly
#   demo-blackout    5k rows/s, 2 replicas, one 18s blackout
#   demo-calm        2k rows/s, 3 replicas, no outages (steady state)
# All preset targets respect command-line overrides (RATE=, REPLICAS=, SYNC=,
# PRODUCE=, MAX_LAG=, ... — see DEMO_OVERRIDES above).
demo-play demo-heavy demo-heavy-heavy demo-max demo-flappy demo-blackout demo-calm: demo-%:
	cd demos && go run ./replication-demo -preset $* $(DEMO_OVERRIDES)

# Run tests with coverage
test-coverage:
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

# Coverage per Go module, over the packages that have tests, each test
# counting for its own package only. A quick look; the badge is
# coverage-unit's number. Testing only packages with tests also works on
# toolchains without `go tool covdata`. Postgres-backed tests skip without
# TEST_PG_DSN.
COVER_MODULES := . coord replication stats cluster node cli query
coverage: ## Coverage per module (packages with tests); CI owns the badge
	@rm -rf .cover && mkdir -p .cover
	@for m in $(COVER_MODULES); do \
	  out=$(CURDIR)/.cover/$$(echo $$m | tr './' '__').out; \
	  pkgs=$$(cd $$m && go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...); \
	  if [ -z "$$pkgs" ]; then printf '%-12s %s\n' $$m "no tests"; continue; fi; \
	  (cd $$m && go test -covermode=atomic -coverprofile=$$out $$pkgs >/dev/null) || exit 1; \
	  printf '%-12s %s\n' $$m $$(cd $$m && go tool cover -func=$$out | awk '/^total:/ {print $$3}'); done

# The badge's number (CI runs the same, with -race): every module's tests,
# each counting for every statefs package it runs (-coverpkg), merged into
# coverage/unit.txt. Postgres-backed tests run with TEST_PG_DSN (cd
# cluster && make up starts one on 127.0.0.1:5566), and skip without it.
# The S3 integration tests run with COVER_S3_ENDPOINT and COVER_S3_BUCKET
# (any S3 store; deploy/ci/coverage.sh says how).
coverage-unit: ## One coverage number over every module (cross-package); TEST_PG_DSN adds the Postgres tests
	deploy/ci/coverage.sh unit coverage/unit.txt
	@deploy/ci/coverage.sh report coverage/unit.txt 20

# The services' own coverage under the kind smoke drills (check, trash,
# accounts), on a NEW throwaway kind cluster (statefs-cov, port 8491;
# NAME= and PORT= pick others), merged with coverage/unit.txt when it
# exists: coverage/total.txt. Deletes the cluster at the end (KEEP=yes
# keeps it). deploy/kind/coverage.sh says how.
coverage-integration: ## Coverage of the services under the kind smoke drills, merged with coverage-unit (throwaway cluster)
	STATEFS_DEMO_NAME=$(or $(NAME),statefs-cov) STATEFS_DEMO_PORT=$(or $(PORT),8491) deploy/kind/coverage.sh

# Run linter
lint:
	@if command -v golangci-lint > /dev/null; then \
		echo "Running golangci-lint..."; \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not found, installing..."; \
		go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest; \
		golangci-lint run ./...; \
	fi

# Format code
fmt:
	go fmt ./...

# Run go vet
vet:
	go vet ./...

# ── GitHub Actions, by hand ───────────────────────────────────────────────────
# Workflows do not run on pull requests: pushes to main trigger them, and
# these targets trigger them on demand for the current branch. Override the branch with BRANCH=<name>.
BRANCH ?= $(shell git rev-parse --abbrev-ref HEAD)

# Trigger the CI workflow (build, vet, lint, tests, integration, perf, coverage).
ci:
	gh workflow run CI --ref $(BRANCH)
	@echo "CI triggered on $(BRANCH); make ci-watch follows it"

# Trigger the image build-and-push workflow.
ci-build:
	gh workflow run "Build and Push" --ref $(BRANCH)
	@echo "Build and Push triggered on $(BRANCH); make ci-watch follows it"

# Follow the most recent run on the branch to completion.
ci-watch:
	@sleep 5; gh run watch $$(gh run list --branch $(BRANCH) --limit 1 --json databaseId --jq '.[0].databaseId') --exit-status

# Build the two CLIs into bin/ (CGO not required): statefs (tenant work and
# `statefs local`, the engine on a data directory) and statefs-admin.
build:
	cd cli && CGO_ENABLED=0 go build -o ../bin/statefs ./cmd/statefs && CGO_ENABLED=0 go build -o ../bin/statefs-admin ./cmd/statefs-admin

# Version bump (defaults to patch version)
# Usage:
#   make version             (patch version bump)
#   make version TYPE=patch  (patch version bump)
#   make version TYPE=minor  (minor version bump)
#   make version TYPE=major  (major version bump)
#
# Uses `git tag --sort=-v:refname` (highest semver tag) rather than
# `git describe` (most-recent-reachable tag) so the bump is always relative to
# the highest released version. Only root tags (v1.2.3) count: py-v* tags
# version the Python client.
#
# The first public root tag is v0.7.1. v0.7.0 and lower were used by
# earlier, unpublished builds on this module path, and a go.sum may still
# hold their hashes. Never tag one of them again: reusing a number for
# different content fails checksum verification.
version:
	@TYPE=$${TYPE:-patch}; \
	echo "Bumping $$TYPE version..."; \
	git fetch --tags; \
	LATEST_TAG=$$(git tag --list 'v[0-9]*' --sort=-v:refname | head -n1); \
	if [[ -z "$$LATEST_TAG" ]]; then \
		if [[ "$$TYPE" == "major" ]]; then \
			MAJOR=1; MINOR=0; PATCH=0; \
		else \
			MAJOR=0; MINOR=7; PATCH=0; \
		fi; \
		OLD_TAG="<none>"; \
	else \
		OLD_TAG="$$LATEST_TAG"; \
		VERSION="$${LATEST_TAG#v}"; \
		IFS='.' read -r MAJOR MINOR PATCH <<< "$$VERSION"; \
		if [[ "$$TYPE" == "major" ]]; then \
			MAJOR=$$((MAJOR + 1)); \
			MINOR=0; \
			PATCH=0; \
		elif [[ "$$TYPE" == "minor" ]]; then \
			MINOR=$$((MINOR + 1)); \
			PATCH=0; \
		else \
			PATCH=$$((PATCH + 1)); \
		fi; \
	fi; \
	NEW_TAG="v$${MAJOR}.$${MINOR}.$${PATCH}"; \
	if git log -1 --pretty=%B | grep -q '\[skip ci\]'; then \
		echo "HEAD is a [skip ci] commit (the coverage badge) — GitHub skips the release run for a tag on it; adding a release commit"; \
		git commit -q --allow-empty -m "release: $$NEW_TAG" && git push -q origin HEAD; \
	fi; \
	git tag -a "$$NEW_TAG" -m "Release $$NEW_TAG"; \
	git push origin "$$NEW_TAG"; \
	echo "➜ bumped $${OLD_TAG} → $${NEW_TAG}"; \
	if command -v gh > /dev/null; then \
		echo "Creating GitHub release for $$NEW_TAG..."; \
		gh release create "$$NEW_TAG" --title "Release $$NEW_TAG" --notes "Release $$NEW_TAG"; \
		echo "✓ GitHub release created"; \
	else \
		echo "⚠️  GitHub CLI (gh) not found. GitHub release not created."; \
		echo "   Install GitHub CLI to enable automatic releases: https://cli.github.com/"; \
	fi

# Aliases for backward compatibility
version-minor:
	@$(MAKE) version TYPE=minor

version-major:
	@$(MAKE) version TYPE=major

# ── statefs-specific benchmark / integration targets ──

bench-all: bench-stress bench-million ## Run all benchmarks

bench-stress: | $(RESULTS_DIR) ## Run stress tests → CSV
	@echo "==> Running stress tests..."
	@$(LOAD_ENV) \
		BENCH_CSV=$(RESULTS_DIR)/stress_$(TIMESTAMP).csv \
		go test -tags=integration -count=1 -v -timeout=5m ./pkg/engine/ \
		-run 'TestStress(MultiNamespace|AppendCompact)' 2>&1 | tee $(RESULTS_DIR)/stress_$(TIMESTAMP).log
	@echo ""
	@echo "==> CSV: $(RESULTS_DIR)/stress_$(TIMESTAMP).csv"
	@echo "==> Log: $(RESULTS_DIR)/stress_$(TIMESTAMP).log"

bench-million: | $(RESULTS_DIR) ## Run million-row test → CSV
	@echo "==> Running million-row test..."
	@$(LOAD_ENV) \
		BENCH_CSV=$(RESULTS_DIR)/million_$(TIMESTAMP).csv \
		go test -tags=integration -count=1 -v -timeout=120m ./pkg/engine/ \
		-run 'TestMillionRows' 2>&1 | tee $(RESULTS_DIR)/million_$(TIMESTAMP).log
	@echo ""
	@echo "==> CSV: $(RESULTS_DIR)/million_$(TIMESTAMP).csv"
	@echo "==> Log: $(RESULTS_DIR)/million_$(TIMESTAMP).log"

# The index benchmark (demos/index-bench): random rows appended plain and
# indexed, every query checked against what the generator knows, then the
# same as a primary feeding a replica over gRPC with both sides compared.
# Repeatable: the seed fixes rows, queries, and expected answers.
INDEX_ROWS ?= 2000000
INDEX_DIMS ?= 64
INDEX_WAL_SYNC ?= always

bench-index: | $(RESULTS_DIR) ## Index benchmark: 2M rows plain, indexed, replicated → CSV + log (INDEX_WAL_SYNC=always|interval|off)
	@echo "==> Index benchmark: $(INDEX_ROWS) rows, $(INDEX_DIMS) dims..."
	@cd demos && go run ./index-bench -rows $(INDEX_ROWS) -dims $(INDEX_DIMS) -mode all -wal-sync $(INDEX_WAL_SYNC) \
		-out ../$(RESULTS_DIR)/index_$(TIMESTAMP).csv 2>&1 | tee ../$(RESULTS_DIR)/index_$(TIMESTAMP).log
	@echo "==> CSV: $(RESULTS_DIR)/index_$(TIMESTAMP).csv"
	@echo "==> Log: $(RESULTS_DIR)/index_$(TIMESTAMP).log"

smoke-index: ## Index smoke: 200k rows through every phase; fails on any discrepancy
	@cd demos && go run ./index-bench -rows 200000 -dims 32 -point-queries 300 -vector-queries 10 -brute-force 3 -mode all

bench-clean: ## Remove all benchmark results
	rm -rf $(RESULTS_DIR)

# Repeatable performance benchmarks. Override on the CLI: `make perftest BENCHTIME=5s BENCHCOUNT=3`.
BENCHTIME ?= 2s
BENCHCOUNT ?= 1

perftest: | $(RESULTS_DIR) ## LOCAL (CPU/disk) perf: WAL append/read/pread, compaction, prefetch model → txt
	@echo "==> Local perf benchmarks (benchtime=$(BENCHTIME) count=$(BENCHCOUNT))..."
	@go test -run '^$$' -bench '^Benchmark' -benchmem -benchtime=$(BENCHTIME) -count=$(BENCHCOUNT) -timeout=30m ./pkg/engine/ \
		| tee $(RESULTS_DIR)/perf_$(TIMESTAMP).txt
	@echo "==> Results: $(RESULTS_DIR)/perf_$(TIMESTAMP).txt"

perftest-s3: | $(RESULTS_DIR) ## NETWORK-bound perf vs S3/MinIO (needs AWS_* env or .env.dev; see docs/evals/performance.md) → txt
	@echo "==> S3 perf benchmarks against endpoint=$${AWS_ENDPOINT_URL:-<unset: start MinIO and export AWS_*>}"
	@$(LOAD_ENV) \
		go test -tags=integration -run '^$$' -bench '^BenchmarkS3' -benchmem -benchtime=$(BENCHTIME) -count=$(BENCHCOUNT) -timeout=30m ./pkg/engine/ \
		| tee $(RESULTS_DIR)/perf_s3_$(TIMESTAMP).txt
	@echo "==> Results: $(RESULTS_DIR)/perf_s3_$(TIMESTAMP).txt"

perftest-manifest: | $(RESULTS_DIR) ## RFC-0002 attribution: isolate manifest vs tier vs seal vs append-path (see docs/evals/throughput-attribution-2026-06-27.md) → txt
	@echo "==> Throughput attribution (2x2 + cliff + scaling; benchtime=$(BENCHTIME) count=$(BENCHCOUNT))..."
	@go test -run '^$$' -bench '^Benchmark(ManifestAttribution|AttribCliff|AttribScaling)$$' -benchtime=$(BENCHTIME) -count=$(BENCHCOUNT) -timeout=30m ./pkg/engine/ \
		| tee $(RESULTS_DIR)/perf_attribution_$(TIMESTAMP).txt
	@echo "==> Results: $(RESULTS_DIR)/perf_attribution_$(TIMESTAMP).txt"

$(RESULTS_DIR):
	@mkdir -p $(RESULTS_DIR)

# Clean up generated files (coverage, demo binary, benchmark results)
clean:
	rm -rf coverage.out coverage.html coverage bin $(RESULTS_DIR)

# Show help
help:
	@echo "Local install (kind):"
	@echo "  install        - The whole stack on a local kind cluster, then prove it (PORT=8480 if 80 is taken)"
	@echo "  up / check / down / status - bring up, prove, tear down, list pods"
	@echo "  show           - Cluster, URLs, configuration, credentials (PASSWORDS=1: the passwords; local kind only)"
	@echo "  install-cluster, install-images, install-chart, install-tenant - make up one step at a time, in that order"
	@echo "  install-s3, install-idp, install-directory, install-members - the chart step, then restart that part"
	@echo ""
	@echo "Available targets:"
	@echo "  build-all      - Build every module (engine + cluster)"
	@echo "  test-all       - Test every module (engine + cluster unit)"
	@echo "  vet-all        - Vet every module"
	@echo "  build-cluster / test-cluster / test-cluster-pg - cluster module alone"
	@echo "                   (cluster/Makefile: up/down start and stop the test Postgres)"
	@echo "  test           - Run all engine tests"
	@echo "  test-wal       - Active-segment WAL tests (race detector)"
	@echo "  test-race      - Whole suite under the race detector"
	@echo "  test-replication - Feed server/client tests: churn, fencing, bootstrap (race)"
	@echo "  test-stats     - Per-component stats endpoint tests (gRPC + HTTP faces)"
	@echo "  demo-replication - LIVE ASCII visualization: primary + N replicas over gRPC,"
	@echo "                   each with /stats + /metrics endpoints the dashboard consumes"
	@echo "                   Overrides (work on ALL demo targets): RATE= PRODUCE= STATS="
	@echo "                     REPLICAS=up/down/cycles,... SYNC=always|interval|rotate|off"
	@echo "                     SYNC_INTERVAL= SHIP_BATCH= ROWS_PER_FILE= NAMESPACES="
	@echo "                     NS_RAMP=5s (namespace step-ladder) MAX_LAG= SLOWDOWN_LAG= VALVE="
	@echo "                     CSV=run.csv (plot-ready samples) PLAIN=true SILENT=true (no drawing)"
	@echo "                   e.g. make demo-max SILENT=true NS_RAMP=5s CSV=run.csv"
	@echo "  demo-play      - THE GAME: kill/revive replicas with keys 1-4, q finishes"
	@echo "  demo-heavy     - Precanned: 20k rows/s, 4 replicas, mixed outages incl. 12s blackout"
	@echo "  demo-heavy-heavy - Precanned: 20k rows/s, 8 replicas - 2 always active, 6 churning"
	@echo "  demo-max       - Precanned: UNCAPPED, interval fsync, 32 namespaces - find the ceiling"
	@echo "  demo-flappy    - Precanned: 3k rows/s, 3 replicas flapping constantly"
	@echo "  demo-blackout  - Precanned: 5k rows/s, 2 replicas, one 18s blackout"
	@echo "  demo-calm      - Precanned: 2k rows/s, 3 replicas, no outages (steady state)"
	@echo "  demo-cluster   - FULL SYSTEM live: real engines + gRPC feed + directory; publish counter, switchover + failover acts, final read-verification (RUN=5m to extend)"
	@echo "  demo-replication-plain - Same, append frames (log/CI friendly)"
	@echo "  test-coverage  - Run tests with coverage report"
	@echo "  coverage       - Coverage per module over packages with tests (quick look)"
	@echo "  coverage-unit  - One coverage number, every module, cross-package (the badge's)"
	@echo "  coverage-integration - Coverage of the services under the kind smoke drills, merged (throwaway cluster)"
	@echo "  lint           - Run golangci-lint"
	@echo "  fmt            - Format Go code"
	@echo "  vet            - Run go vet"
	@echo "  build          - Build the CLIs (statefs, statefs-admin → bin/)"
	@echo "  version        - Create a version, git tag and GitHub release"
	@echo "                   Usage:"
	@echo "                     make version            (patch version bump, default)"
	@echo "                     make version TYPE=patch (patch version bump)"
	@echo "                     make version TYPE=minor (minor version bump)"
	@echo "                     make version TYPE=major (major version bump)"
	@echo "  version-minor  - Alias for 'make version TYPE=minor'"
	@echo "  version-major  - Alias for 'make version TYPE=major'"
	@echo "  bench-all      - Run all benchmarks (stress + million-row) → CSV"
	@echo "  bench-stress   - Run stress tests → CSV (loads .env.dev for AWS creds)"
	@echo "  bench-million  - Run the million-row test → CSV"
	@echo "  bench-clean    - Remove all benchmark results"
	@echo "  perftest       - Repeatable LOCAL perf benchmarks (WAL/compaction/prefetch) → bench-results/perf_*.txt"
	@echo "                   Override: make perftest BENCHTIME=5s BENCHCOUNT=3"
	@echo "  perftest-s3    - Network-bound perf vs S3/MinIO (needs AWS_* or .env.dev) → bench-results/perf_s3_*.txt"
	@echo "  clean          - Clean up generated files"
	@echo "  help           - Show this help message"
	@echo ""
	@echo "Note: GitHub releases require the GitHub CLI (gh) to be installed."
	@echo "      Install from: https://cli.github.com/"

# The two statefs CLIs, installed from THIS tree into $STATEFS_INSTALL_DIR
# (default ~/.local/bin): statefs (developers and tenant users) and
# statefs-admin (operators). The install REMOVES the retired names
# (sfsctl, statefsctl, sfsadm, statefsadm, sfsops, statefsops) from that
# directory when they are old binaries or links to the two tools; a link
# to anything else stays. Release binaries instead:
# make install-cli-release (scripts/install-cli.sh).
# CLI_DEFAULT_DOMAIN bakes in the installation the tools assume when none
# is named (verbs.DefaultDomain); empty, the open-source default, means
# every tool asks for --directory / DIRECTORY_URL / STATEFS_DOMAIN.
# CLI_VERSION is what `statefs version` prints (cli/internal/version).
STATEFS_INSTALL_DIR ?= $(HOME)/.local/bin
CLI_DEFAULT_DOMAIN ?=
CLI_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
CLI_COMMIT ?= $(shell git rev-parse --short=7 HEAD 2>/dev/null)
CLI_VERSION_PKG = github.com/quantumwake/statefs/cli/internal/version
CLI_LDFLAGS = -s -w -X github.com/quantumwake/statefs/cli/internal/verbs.DefaultDomain=$(CLI_DEFAULT_DOMAIN) \
  -X $(CLI_VERSION_PKG).Version=$(CLI_VERSION) -X $(CLI_VERSION_PKG).Commit=$(CLI_COMMIT) \
  -X $(CLI_VERSION_PKG).Date=$(shell date -u +%Y-%m-%d)
CLI_TOOLS = statefs statefs-admin
CLI_RETIRED = sfsctl:statefs statefsctl:statefs sfsadm:statefs-admin statefsadm:statefs-admin sfsops:statefs-admin statefsops:statefs-admin
install-cli: ## Build statefs + statefs-admin into ~/.local/bin (removes the retired names)
	mkdir -p $(STATEFS_INSTALL_DIR)
	@for t in $(CLI_TOOLS); do \
	  (cd cli && go build -ldflags "$(CLI_LDFLAGS)" -o $(STATEFS_INSTALL_DIR)/$$t ./cmd/$$t) || exit 1; \
	  echo "installed $(STATEFS_INSTALL_DIR)/$$t ($(CLI_VERSION))"; \
	done
	@for p in $(CLI_RETIRED); do \
	  f="$(STATEFS_INSTALL_DIR)/$${p%%:*}"; \
	  if [ -L "$$f" ]; then \
	    case "$$(basename "$$(readlink "$$f")")" in statefs|statefs-admin) ;; *) continue ;; esac; \
	  elif [ ! -f "$$f" ]; then continue; fi; \
	  rm -f -- "$$f" && echo "removed $$f (retired name; use $${p#*:})"; \
	done
	@case ":$$PATH:" in *":$(STATEFS_INSTALL_DIR):"*) ;; *) echo "note: add $(STATEFS_INSTALL_DIR) to PATH";; esac
# Proof that install-cli works on Linux images, both architectures: build
# a throwaway image per platform that installs and RUNS the binaries. The
# foreign arch runs under QEMU (Docker Desktop / CI setup-qemu) — slower.
# A platform passes only when docker build exits 0 AND prints the
# "install-cli OK" line. CLI_TEST_RUN changes every run, so the test steps
# never come from the build cache (a cached step prints nothing).
CLI_TEST_PLATFORMS ?= linux/arm64 linux/amd64
test-install-cli: ## Prove make install-cli works in Linux images (arm64 + amd64)
	@for p in $(CLI_TEST_PLATFORMS); do \
	  echo "== install-cli on $$p"; \
	  out=$$(docker build --platform $$p -f deploy/docker/Dockerfile.cli-test -t statefs-cli-test:$${p##*/} \
	    --build-arg CLI_TEST_RUN=$$(date +%s) --progress=plain . 2>&1); rc=$$?; \
	  printf '%s\n' "$$out" | grep -E "install-cli OK|removed /|ERROR|error:"; \
	  if [ $$rc -ne 0 ] || ! printf '%s\n' "$$out" | grep -q "install-cli OK on"; then \
	    echo "FAIL: install-cli on $$p (docker build exit $$rc)"; exit 1; \
	  fi; \
	done
install-cli-release: ## Install the two CLIs from the latest GitHub release
	./scripts/install-cli.sh

