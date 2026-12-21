.PHONY: all test help tests tests-coverage check-coverage build build-api build-worker build-taxonomy-preflight build-backfill-embeddings build-backfill-translations build-backfill-classify run run-api run-worker run-backfill-embeddings run-backfill-translations run-backfill-classify init-db clean docker-up docker-down docker-clean deps install-tools check-golangci-lint fmt lint lint-new lint-openapi dev-setup test-all test-unit schemathesis install-hooks migrate-status migrate-validate river-migrate
.PHONY: test-embedding-harness

# Aliases for checkmake/lint expectations
all: build
test: test-all

# Default target - show help
help:
	@echo "Available targets:"
	@echo "  make help             - Show this help message"
	@echo "  make dev-setup        - Set up development environment (docker, deps, tools, schema, hooks)"
	@echo "  make build                    - Build hub-api and hub-worker"
	@echo "  make build-taxonomy-preflight - Build the taxonomy upgrade preflight utility"
	@echo "  make build-api                - Build hub-api only (bin/hub-api)"
	@echo "  make build-worker             - Build hub-worker only (bin/hub-worker)"
	@echo "  make build-backfill-embeddings - Build the backfill-embeddings command"
	@echo "  make build-backfill-translations - Build the backfill-translations command"
	@echo "  make build-backfill-classify - Build the backfill-classify command"
	@echo "  make run              - Run River migrations, then hub-api and hub-worker"
	@echo "  make run-api          - Run the API server only (hub-api)"
	@echo "  make run-worker       - Run the worker only (hub-worker)"
	@echo "  make run-backfill-embeddings - Run the backfill-embeddings command (enqueues embedding jobs; loads .env)"
	@echo "  make run-backfill-translations - Run the backfill-translations command (enqueues translation jobs; loads .env)"
	@echo "  make run-backfill-classify TYPE=sentiment|emotions - Run the classify backfill (enqueues jobs for NULL rows; loads .env)"
	@echo "  make test-unit        - Run unit tests (fast, no database)"
	@echo "  make tests            - Run integration tests"
	@echo "  make test-embedding-harness - Run the embedding recovery and load harness against a disposable database"
	@echo "  make test-all         - Run all tests (unit + integration)"
	@echo "  make tests-coverage   - Run tests with coverage report"
	@echo "  make check-coverage   - Run tests and fail if coverage below COVERAGE_THRESHOLD"
	@echo "  make init-db          - Initialize database schema (run migrations with goose)"
	@echo "  make migrate-status   - Show migration status"
	@echo "  make migrate-validate - Validate migration files (no DB)"
	@echo "  make river-migrate    - Run River job queue migrations (required for webhook delivery)"
	@echo "  make fmt              - Format code"
	@echo "  make lint             - Run linter (includes format checks)"
	@echo "  make lint-new         - Run linter only on new code since base (default origin/main; for CI set LINT_BASE_REV to PR base SHA)"
	@echo "  make deps             - Install Go dependencies"
	@echo "  make install-tools    - Install development tools (golangci-lint, govulncheck, goose)"
	@echo "  make install-hooks    - Install git hooks"
	@echo "  make docker-up        - Start Docker containers"
	@echo "  make docker-down      - Stop Docker containers"
	@echo "  make docker-clean     - Stop Docker containers and remove volumes"
	@echo "  make clean            - Clean build artifacts"
	@echo "  make schemathesis     - Run Schemathesis API tests (requires API server running)"
	@echo "  make lint-openapi     - Lint OpenAPI spec with Spectral"

# Lint OpenAPI spec with Spectral
lint-openapi:
	npx --yes @stoplight/spectral-cli@6 lint openapi.yaml

# Run all tests (integration tests in tests/ directory).
# Loads .env if present so DATABASE_URL (e.g. port 5433) is used when Postgres runs on a non-default port.
tests:
	@echo "Running integration tests..."
	@(set -a && [ -f .env ] && . ./.env && set +a; go test ./tests/... -v -timeout 300s)

# The harness starts the shipping binaries with an isolated environment and its own provider.
test-embedding-harness: build
	HUB_EMBEDDING_HARNESS_BIN="$(CURDIR)/bin" go test ./tests/embeddingharness -count=1 -v -timeout=3m

# Run unit tests (fast, no database required)
test-unit:
	@echo "Running unit tests..."
	go test ./cmd/api ./cmd/worker ./internal/... -v

# Run all tests (unit + integration)
test-all: test-unit tests
	@echo "All tests passed!"

# Run tests with package-instrumented coverage (unit + integration).
# Integration tests live in tests/, so coverpkg is required for those tests to count against app packages.
tests-coverage:
	@echo "Running tests with coverage..."
	@(set -a && [ -f .env ] && . ./.env && set +a; go test ./cmd/api ./internal/... ./pkg/... ./tests/... -v -coverpkg=./cmd/api,./internal/...,./pkg/... -coverprofile=coverage.out)
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

# Minimum coverage threshold (percent). Fails if coverage falls below this.
COVERAGE_THRESHOLD ?= 15

# Check coverage threshold (fail if below COVERAGE_THRESHOLD).
# Uses package-instrumented coverage so integration tests contribute to app package coverage.
check-coverage:
	@echo "Running tests with coverage (threshold: $(COVERAGE_THRESHOLD)%)..."
	@(set -a && [ -f .env ] && . ./.env && set +a; go test ./cmd/api ./internal/... ./pkg/... ./tests/... -coverpkg=./cmd/api,./internal/...,./pkg/... -coverprofile=coverage.out)
	@COV=$$(go tool cover -func=coverage.out | \tail -1 | awk '{gsub(/%/, ""); print $$3}') && \
	if [ -z "$$COV" ] || ! awk -v c="$$COV" -v t="$(COVERAGE_THRESHOLD)" 'BEGIN { exit (c+0 >= t) ? 0 : 1 }'; then \
		echo ""; \
		echo "❌ Coverage $$COV% is below threshold $(COVERAGE_THRESHOLD)%"; \
		go tool cover -func=coverage.out | tail -5; \
		exit 1; \
	fi && \
	echo "✅ Coverage $$COV% meets threshold $(COVERAGE_THRESHOLD)%"

# Build hub-api and hub-worker
build: build-api build-worker
	@echo "Binaries created: bin/hub-api, bin/hub-worker"

# Build the API server (hub-api)
build-api:
	@echo "Building hub-api..."
	go build -o bin/hub-api ./cmd/api
	@echo "Binary created: bin/hub-api"

# Build the read-only taxonomy upgrade preflight utility.
build-taxonomy-preflight:
	go build -o bin/taxonomy-preflight ./cmd/taxonomy-preflight

# Build the worker (hub-worker)
build-worker:
	@echo "Building hub-worker..."
	go build -o bin/hub-worker ./cmd/worker
	@echo "Binary created: bin/hub-worker"

# Build the backfill-embeddings command (enqueues embedding jobs; requires DATABASE_URL)
build-backfill-embeddings:
	@echo "Building backfill-embeddings..."
	go build -o bin/backfill-embeddings ./cmd/backfill-embeddings
	@echo "Binary created: bin/backfill-embeddings"

# Build the backfill-translations command (enqueues translation jobs; requires DATABASE_URL)
build-backfill-translations:
	@echo "Building backfill-translations..."
	go build -o bin/backfill-translations ./cmd/backfill-translations
	@echo "Binary created: bin/backfill-translations"

# Build the backfill-classify command (enqueues sentiment/emotions jobs for NULL rows; requires DATABASE_URL)
build-backfill-classify:
	@echo "Building backfill-classify..."
	go build -o bin/backfill-classify ./cmd/backfill-classify
	@echo "Binary created: bin/backfill-classify"

# Run the backfill-embeddings command (loads .env for DATABASE_URL etc.). Requires .env; fails fast if missing.
run-backfill-embeddings:
	@if [ ! -f .env ]; then echo "Error: .env file required. Copy .env.example to .env and configure."; exit 1; fi && \
	(set -a && . ./.env && set +a && go run ./cmd/backfill-embeddings)

# Run the backfill-translations command (loads .env for DATABASE_URL etc.). Requires .env; fails fast if missing.
run-backfill-translations:
	@if [ ! -f .env ]; then echo "Error: .env file required. Copy .env.example to .env and configure."; exit 1; fi && \
	(set -a && . ./.env && set +a && go run ./cmd/backfill-translations)

# Run the backfill-classify command for one enrichment type (loads .env).
# Usage: make run-backfill-classify TYPE=sentiment|emotions
run-backfill-classify:
	@if [ ! -f .env ]; then echo "Error: .env file required. Copy .env.example to .env and configure."; exit 1; fi
	@if [ -z "$(TYPE)" ]; then echo "Error: TYPE is required. Usage: make run-backfill-classify TYPE=sentiment|emotions"; exit 1; fi
	@set -a && . ./.env && set +a && go run ./cmd/backfill-classify -type $(TYPE)

define RUN_LOCAL_APP
set -Eeuo pipefail
worker_pid=""
api_pid=""
started_pid=""
state_dir="$$(mktemp -d "$${TMPDIR:-/tmp}/hub-run.XXXXXX")"
event_pipe="$$state_dir/process-events"
mkfifo "$$event_pipe"
stop_process() {
	pid="$${1:-}"
	name="$$2"
	if [ -z "$$pid" ] || ! kill -0 "$$pid" 2>/dev/null; then return; fi
	echo "Stopping $$name..."
	pkill -TERM -P "$$pid" 2>/dev/null || true
	kill -TERM "$$pid" 2>/dev/null || true
	wait "$$pid" 2>/dev/null || true
}
cleanup() {
	status=$$?
	trap - INT TERM EXIT
	stop_process "$$api_pid" "hub-api"
	stop_process "$$worker_pid" "hub-worker"
	rm -rf "$$state_dir"
	exit "$$status"
}
run_and_report() {
	name="$$1"
	shift
	(set +e; "$$@"; status=$$?; printf '%s %s\n' "$$name" "$$status" >"$$event_pipe" || true; exit "$$status") &
	started_pid=$$!
}
trap cleanup EXIT
trap 'echo "Stopping hub-api and hub-worker..."; exit 130' INT
trap 'echo "Stopping hub-api and hub-worker..."; exit 143' TERM
echo "Starting hub-worker..."
run_and_report hub-worker go run ./cmd/worker
worker_pid="$$started_pid"
echo "Starting hub-api..."
run_and_report hub-api go run ./cmd/api
api_pid="$$started_pid"
read -r exited_process exit_status <"$$event_pipe"
case "$$exited_process" in
	hub-worker)
		echo "hub-worker exited unexpectedly with status $$exit_status; stopping hub-api."
		stop_process "$$api_pid" "hub-api"
		if [ "$$exit_status" -eq 0 ]; then exit 1; fi
		exit "$$exit_status"
		;;
	hub-api)
		echo "hub-api exited with status $$exit_status; stopping hub-worker."
		stop_process "$$worker_pid" "hub-worker"
		exit "$$exit_status"
		;;
	*)
		echo "Unknown process event from local runner: $$exited_process" >&2
		exit 1
		;;
esac
endef
export RUN_LOCAL_APP

# Run the full local app: apply River migrations, then supervise hub-worker and hub-api together.
# Config: .env if present, else environment variables; env vars override .env. Copy .env.example to .env or set env vars.
run: river-migrate
	@bash -c "$$RUN_LOCAL_APP"

# Run the API server only (hub-api).
run-api:
	@echo "Starting hub-api..."
	go run ./cmd/api

# Run the worker only (hub-worker). Config: .env if present, else env vars (same as run). Requires DATABASE_URL; API_KEY not required.
run-worker:
	@echo "Starting hub-worker..."
	go run ./cmd/worker

# Initialize database schema (run goose migrations up)
init-db:
	@echo "Running migrations..."
	@command -v goose >/dev/null 2>&1 || { echo "Error: goose not found. Install with: make install-tools"; exit 1; }
	@if [ -f .env ]; then \
		export $$(grep -v '^#' .env | xargs) && \
		if [ -z "$$DATABASE_URL" ]; then \
			echo "Error: DATABASE_URL not found in .env file"; \
			exit 1; \
		fi && \
		goose -dir migrations postgres "$$DATABASE_URL" up; \
	else \
		if [ -z "$$DATABASE_URL" ]; then \
			echo "Error: DATABASE_URL environment variable is not set"; \
			echo "Please set it or create a .env file with DATABASE_URL"; \
			exit 1; \
		fi && \
		goose -dir migrations postgres "$$DATABASE_URL" up; \
	fi
	@echo "Migrations applied successfully"

# Show migration status (requires DATABASE_URL)
migrate-status:
	@command -v goose >/dev/null 2>&1 || { echo "Error: goose not found. Install with: make install-tools"; exit 1; }
	@if [ -f .env ]; then export $$(grep -v '^#' .env | xargs); fi && \
	if [ -z "$$DATABASE_URL" ]; then \
		echo "Error: DATABASE_URL not set"; exit 1; \
	fi && \
	goose -dir migrations postgres "$$DATABASE_URL" status

# Validate migration files (no database required)
migrate-validate:
	@command -v goose >/dev/null 2>&1 || { echo "Error: goose not found. Install with: make install-tools"; exit 1; }
	@goose -dir migrations validate
	@echo "Migration files are valid"

# Run River job queue migrations (required for webhook delivery)
river-migrate:
	@command -v river >/dev/null 2>&1 || { echo "Error: river CLI not found. Install with: make install-tools or go install github.com/riverqueue/river/cmd/river@$(RIVER_VERSION)"; exit 1; }
	@if [ -f .env ]; then \
		export $$(grep -v '^#' .env | xargs) && \
		if [ -z "$$DATABASE_URL" ]; then echo "Error: DATABASE_URL not found in .env"; exit 1; fi && \
		river migrate-up --database-url "$$DATABASE_URL"; \
	else \
		if [ -z "$$DATABASE_URL" ]; then echo "Error: DATABASE_URL not set"; exit 1; fi && \
		river migrate-up --database-url "$$DATABASE_URL"; \
	fi
	@echo "River migrations applied"

# Start Docker containers
docker-up:
	@echo "Starting Docker containers..."
	docker compose up -d
	@echo "Waiting for services to be ready..."
	@sleep 3
	@docker compose ps

# Stop Docker containers
docker-down:
	@echo "Stopping Docker containers..."
	docker compose down

# Stop and remove volumes
docker-clean:
	@echo "Stopping Docker containers and removing volumes..."
	docker compose down -v

# Clean build artifacts
clean:
	@echo "Cleaning build artifacts..."
	rm -rf bin/
	rm -f coverage.out coverage.html
	@echo "Clean complete"

# Install dependencies
deps:
	@echo "Installing dependencies..."
	go mod download
	go mod tidy
	@echo "Dependencies installed"

# Install development tools
# Tool versions - update these periodically
GOLANGCI_LINT_VERSION := v2.15.0
GOVULNCHECK_VERSION := v1.9.0
GOOSE_VERSION := v3.30.0
RIVER_VERSION := v0.51.2
# Use the path `go install` (make install-tools) writes to, not PATH: GOBIN, else the
# first GOPATH entry's bin. Resolved in the shell so a directory with spaces survives;
# recipes quote it. Recursive (?=), so `go env` runs only when a target uses it.
GOLANGCI_LINT ?= $(shell d="$$(go env GOBIN)"; [ -n "$$d" ] || d="$$(go env GOPATH | cut -d: -f1)/bin"; printf '%s/golangci-lint' "$$d")

install-tools:
	@echo "Installing development tools..."
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	go install github.com/riverqueue/river/cmd/river@$(RIVER_VERSION)
	@echo "Tools installed (golangci-lint $(GOLANGCI_LINT_VERSION), govulncheck $(GOVULNCHECK_VERSION), goose $(GOOSE_VERSION), river $(RIVER_VERSION))"

# Keep local fmt/lint on the same golangci-lint version as CI; a stale binary can pass
# locally and fail code-quality.yml.
check-golangci-lint:
	@test -x "$(GOLANGCI_LINT)" || { echo "Error: golangci-lint not found at $(GOLANGCI_LINT). Install it with: make install-tools (needs go on PATH)"; exit 1; }
	@installed=$$("$(GOLANGCI_LINT)" version 2>/dev/null | awk '{print $$4}'); \
	pinned="$(GOLANGCI_LINT_VERSION)"; \
	if [ "$${installed#v}" != "$${pinned#v}" ]; then \
		echo "Error: golangci-lint $${installed:-unknown} does not match pinned $${pinned}. Install it with: make install-tools"; \
		exit 1; \
	fi

# Format code (golangci-lint applies gofumpt + gci from .golangci.yml formatters).
fmt: check-golangci-lint
	@echo "Formatting code..."
	"$(GOLANGCI_LINT)" fmt ./...
	@echo "Code formatted"

# Lint code
lint: check-golangci-lint
	@echo "Linting code..."
	"$(GOLANGCI_LINT)" run ./...

# Lint only new code since base branch (for CI: fail on new issues, not existing ones).
# Default: origin/main so results don't depend on stale local main. When LINT_BASE_REV
# is origin/main we fetch first so the baseline is up to date; in CI set LINT_BASE_REV
# to the PR base commit SHA (e.g. GITHUB_BASE_SHA) for determinism.
LINT_BASE_REV ?= origin/main
lint-new: check-golangci-lint
	@echo "Linting new code since $(LINT_BASE_REV)..."
	@if [ "$(LINT_BASE_REV)" = "origin/main" ]; then git fetch origin main; fi
	"$(GOLANGCI_LINT)" run --new-from-rev=$(LINT_BASE_REV) ./...

# Install git hooks from .githooks directory
install-hooks:
	@echo "Installing git hooks..."
	@if [ -d .githooks ]; then \
		cp .githooks/pre-commit .git/hooks/pre-commit && \
		chmod +x .git/hooks/pre-commit && \
		echo "✅ Git hooks installed successfully"; \
	else \
		echo "Error: .githooks directory not found"; \
		exit 1; \
	fi

# Run everything needed for development
dev-setup: docker-up deps install-tools init-db install-hooks
	@echo "Development environment ready!"
	@echo "Set API_KEY environment variable for authentication"
	@echo "Run 'make run' to apply River migrations and start hub-api with hub-worker"

# Run Schemathesis API tests (all phases for thorough local testing)
# Phases: examples (schema examples), coverage (boundary values), stateful (API sequences), fuzzing (random)
# This runs more thorough tests than CI to find edge-case bugs.
# Requires: API server running (make run in another terminal)
# Requires: uvx (install via: curl -LsSf https://astral.sh/uv/install.sh | sh)
# Uses PORT from .env if set, otherwise 8080.
schemathesis:
	@echo "Running Schemathesis API tests (all phases)..."
	@echo "This is deeper testing than CI - may find edge-case bugs."
	@export PATH="$$HOME/.local/bin:$$PATH" && \
	if [ -f .env ]; then \
		export $$(grep -v '^#' .env | xargs) && \
		if [ -z "$$API_KEY" ]; then \
			echo "Warning: API_KEY not found in .env file, tests may fail authentication"; \
		fi && \
		uvx schemathesis run ./openapi.yaml \
			--url "http://localhost:$${PORT:-8080}" \
			--header "Authorization: Bearer $${API_KEY:-test-api-key-12345}" \
			--checks all \
			--phases examples,coverage,stateful,fuzzing \
			--max-examples 50; \
	else \
		if [ -z "$$API_KEY" ]; then \
			echo "Error: API_KEY environment variable is not set and .env file not found"; \
			echo "Please set API_KEY or create a .env file"; \
			exit 1; \
		fi && \
		uvx schemathesis run ./openapi.yaml \
			--url "http://localhost:$${PORT:-8080}" \
			--header "Authorization: Bearer $$API_KEY" \
			--checks all \
			--phases examples,coverage,stateful,fuzzing \
			--max-examples 50; \
	fi
