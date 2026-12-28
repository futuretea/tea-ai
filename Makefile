.PHONY: help vet lint build build-check cross-check test test-go fuzz-smoke guard secrets ci

.DEFAULT_GOAL := ci

help: ## Show available local CI targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-14s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

vet: ## Run go vet across all packages
	go vet ./...

lint: ## Run golangci-lint (bodyclose, exhaustive, staticcheck, errcheck)
	@command -v golangci-lint >/dev/null 2>&1 || { echo "error: golangci-lint not found on PATH" >&2; exit 1; }
	@if go version | grep -q 'go1\.27' && golangci-lint --version | grep -q 'built with go1\.26'; then \
		GOTOOLCHAIN=go1.26.1 golangci-lint run ./...; \
	else \
		golangci-lint run ./...; \
	fi

build: ## Build zero-CGO tea-ai binary in repository root
	CGO_ENABLED=0 go build -o tea-ai ./cmd/tea-ai

build-check: ## Verify zero-CGO build without leaving workspace artifacts
	@tmpbin=$$(mktemp) && trap 'rm -f "$$tmpbin"' EXIT && CGO_ENABLED=0 go build -o "$$tmpbin" ./cmd/tea-ai

cross-check: ## Verify zero-CGO cross-compilation (including tests) for Linux and Windows
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -exec true -run=^$$ ./...
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -exec true -run=^$$ ./...
	@tmp1=$$(mktemp) && tmp2=$$(mktemp) && trap 'rm -f "$$tmp1" "$$tmp2"' EXIT && \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$$tmp1" ./cmd/tea-ai && \
		CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o "$$tmp2" ./cmd/tea-ai

test-go: ## Run Go unit and integration tests with race detector
	go test -race -count=1 ./...

fuzz-smoke: ## Run short fuzz smoke checks on parsers and redaction
	@for pkg in $$(go list ./...); do \
		fuzzes=$$(go test -list='^Fuzz' "$$pkg" 2>/dev/null | grep '^Fuzz' || true); \
		for f in $$fuzzes; do \
			echo "Fuzzing $$pkg $$f (3s)..."; \
			go test -run=^$$ -fuzz="^$${f}$$" -fuzztime=3s "$$pkg" || exit 1; \
		done; \
	done

guard: ## Run tea-guard full static contract check and rule fixture tests
	@command -v tea-guard >/dev/null 2>&1 || { echo "error: tea-guard not found on PATH" >&2; exit 1; }
	tea-guard check --all --format agent
	tea-guard test --format agent

secrets: ## Scan working tree for leaked secrets via gitleaks
	@command -v gitleaks >/dev/null 2>&1 || { echo "error: gitleaks not found on PATH" >&2; exit 1; }
	gitleaks detect --source . --no-git

test: vet test-go cross-check ## Run vet, race tests, and cross-platform compile checks

ci: vet lint build-check cross-check test-go fuzz-smoke guard secrets ## Run full local CI gate
	@echo "local CI passed"
