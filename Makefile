.PHONY: help vet lint build build-check cross-check test test-go test-ext fuzz-smoke guard secrets npm-stage ci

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

cross-check: ## Verify zero-CGO cross-compilation (including tests) for macOS, Linux, and Windows
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go test -exec true -run=^$$ ./...
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -exec true -run=^$$ ./...
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -exec true -run=^$$ ./...
	@tmp1=$$(mktemp) && tmp2=$$(mktemp) && tmp3=$$(mktemp) && trap 'rm -f "$$tmp1" "$$tmp2" "$$tmp3"' EXIT && \
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o "$$tmp1" ./cmd/tea-ai && \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$$tmp2" ./cmd/tea-ai && \
		CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o "$$tmp3" ./cmd/tea-ai

test-go: ## Run Go unit and integration tests with race detector
	go test -race -count=1 ./...

test-ext: ## Run @futuretea/tea extension and 5-platform npm packaging tests
	node --test integrations/tea/tea-ai-ext.test.mjs scripts/stage-npm-packages.test.mjs

npm-stage: ## Build 5-platform zero-CGO binaries and stage npm packages into dist/npm (override VERSION=x.y.z)
	@ver="$${VERSION:-0.1.0-dev}"; \
	mkdir -p dist/bin; \
	for target in darwin/arm64/darwin-arm64/ darwin/amd64/darwin-x64/ linux/amd64/linux-x64-gnu/ linux/arm64/linux-arm64-gnu/ windows/amd64/win32-x64-msvc/.exe; do \
		goos="$${target%%/*}"; rest="$${target#*/}"; goarch="$${rest%%/*}"; rest="$${rest#*/}"; id="$${rest%%/*}"; ext="$${rest#*/}"; \
		CGO_ENABLED=0 GOOS="$$goos" GOARCH="$$goarch" go build -trimpath -ldflags "-s -w -X main.version=$$ver" -o "dist/bin/tea-ai-$$id$$ext" ./cmd/tea-ai || exit 1; \
	done; \
	node scripts/stage-npm-packages.mjs --version "$$ver" --bin-dir dist/bin --out dist/npm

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

secrets: ## Scan git history, staged index, and non-ignored working tree for leaked secrets via gitleaks
	@command -v gitleaks >/dev/null 2>&1 || { echo "error: gitleaks not found on PATH" >&2; exit 1; }
	@if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then \
		gitleaks git --redact --log-opts="--all" . && \
		gitleaks git --redact --staged . && \
		tmpdir=$$(mktemp -d) && trap 'rm -rf "$$tmpdir"' EXIT && \
		git ls-files -z -co --exclude-standard | xargs -0 sh -c 'set -e; dst=$$1; shift; for f do [ -f "$$f" ] && [ ! -L "$$f" ] || continue; mkdir -p -- "$$dst/$$(dirname -- "$$f")" && cp -p -- "$$f" "$$dst/$$f"; done' _ "$$tmpdir" && \
		(cd "$$tmpdir" && gitleaks dir --redact .); \
	else \
		gitleaks dir --redact .; \
	fi

test: vet test-go test-ext cross-check ## Run vet, race tests, extension tests, and cross-platform compile checks

ci: vet lint build-check cross-check test-go test-ext fuzz-smoke guard secrets ## Run full local CI gate
	@echo "local CI passed"
