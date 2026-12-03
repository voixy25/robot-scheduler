# Developer tasks. Run `make` or `make help` to list them.
SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go
UV ?= uv
BINARY := bin/robot-scheduler

GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT_DIR := $(CURDIR)/.tools/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOLANGCI_LINT := $(GOLANGCI_LINT_DIR)/golangci-lint

# `make run BACKEND=yolo RUN_ARGS='--source live --camera webcam:0'`
BACKEND ?= sim
RUN_ARGS ?= --serve --web 127.0.0.1:8080 --metrics 127.0.0.1:9100

JS_ASSETS := $(filter-out %.min.js,$(wildcard internal/dashboard/assets/*.js))

.PHONY: help proto sync test test-go test-py lint lint-go lint-py lint-js build run \
	docker-build up down clean

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*## "} {printf "  %-13s %s\n", $$1, $$2}'

proto: ## Regenerate Go and Python gRPC bindings from proto/
	./scripts/generate.sh

sync: ## Install the locked Python dev environment into .venv
	$(UV) sync --frozen --inexact

test: test-go test-py ## Run all Go (race detector) and Python tests

test-go: ## Run Go tests with the race detector
	$(GO) test -race ./...

test-py: sync ## Run sidecar unit tests and the cross-language e2e suite
	$(UV) run --frozen pytest

lint: lint-go lint-py lint-js ## Lint the Go backend, Python sidecar and dashboard scripts

lint-go: $(GOLANGCI_LINT) ## gofmt, go vet and golangci-lint
	@unformatted="$$(gofmt -l .)"; if [[ -n "$$unformatted" ]]; then \
		echo "gofmt needed:" >&2; echo "$$unformatted" >&2; exit 1; fi
	$(GO) vet ./...
	$(GOLANGCI_LINT) run ./...

$(GOLANGCI_LINT):
	GOBIN=$(GOLANGCI_LINT_DIR) $(GO) install \
		github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint-py: sync ## ruff
	$(UV) run --frozen ruff check .

lint-js: ## Syntax-check dashboard JavaScript (needs node)
	@if ! command -v node >/dev/null; then echo "node not found; skipping lint-js" >&2; exit 0; fi; \
		for file in $(JS_ASSETS); do node --check "$$file"; done

build: ## Compile the Go binary (dashboard assets are embedded) to bin/
	@mkdir -p $(dir $(BINARY))
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BINARY) ./cmd/robot-scheduler

run: ## Start the sidecar and scheduler locally (BACKEND=sim|yolo, RUN_ARGS=...)
	./run.sh $(BACKEND) $(RUN_ARGS)

docker-build: ## Build the scheduler and sidecar images
	docker compose build

up: ## Run both containers (dashboard :8080, metrics :9100)
	docker compose up --build

down: ## Stop the containers
	docker compose down

clean: ## Remove build output
	rm -rf bin
