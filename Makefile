.DEFAULT_GOAL := help
.PHONY: help
.PHONY: build
.PHONY: dev
.PHONY: test test-all test-unit test-integration test-external test-race test-coverage
.PHONY: quality format lint vet lint-arch lint-arch-map fix
.PHONY: install
.PHONY: tidy verify
.PHONY: proto-gen
.PHONY: clean

# Build variables
BINARY_NAME := awf
BINARY_DIR := bin
CMD_DIR := ./cmd/awf
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS := -ldflags "-X github.com/awf-project/cli/internal/interfaces/cli.Version=$(VERSION) \
	-X github.com/awf-project/cli/internal/interfaces/cli.Commit=$(COMMIT) \
	-X github.com/awf-project/cli/internal/interfaces/cli.BuildDate=$(BUILD_DATE)"

##@ General
help: ## Show available targets
	@printf '%s\n' 'AWF - AI Workflow CLI' 'Usage: make [target]'
	@awk -F ':' ' \
		/^##@ / { section = substr($$0, 5) } \
		/^[[:alnum:]_-]+:.*## / { \
			name[++count] = $$1; group[count] = section; \
			sub(/^[^:]+:[^#]*## /, ""); description[count] = $$0; \
			if (length(name[count]) > width) width = length(name[count]); \
		} \
		END { \
			for (i = 1; i <= count; i++) { \
				if (group[i] != group[i-1]) printf "\n%s\n", group[i]; \
				printf "  %-*s  %s\n", width, name[i], description[i]; \
			} \
		}' $(MAKEFILE_LIST)

##@ Build
build: ## Build the binary in ./bin/awf
	@mkdir -p $(BINARY_DIR)
	go build $(LDFLAGS) -o $(BINARY_DIR)/$(BINARY_NAME) $(CMD_DIR)

##@ Development
dev: ## Run without building
	go run $(LDFLAGS) $(CMD_DIR)

##@ Tests
test: ## Run fast tests (excludes real CLI calls)
	# Keep parallel test links off small /tmp mounts unless Go is configured otherwise.
	@workdir="$$(go env GOTMPDIR)" && \
		if [ -z "$$workdir" ]; then \
			workdir="$(CURDIR)/$(BINARY_DIR)/.go-tmp"; \
			mkdir -p "$$workdir" || exit 1; \
		fi && \
		GOTMPDIR="$$workdir" go test -v ./...

test-all: ## Run all tests with the integration tag
	go test -v -tags=integration ./...

test-unit: ## Run unit tests
	go test -v ./internal/... ./pkg/...

test-integration: ## Run integration tests with real CLI calls
	go test -v -tags=integration ./internal/infrastructure/agents/... ./tests/integration/...

test-external: ## Run external tests (requires claude, codex, gemini and opencode)
	go test -v -tags=external ./...

test-race: ## Run tests with the race detector
	go test -race ./...

test-coverage: ## Generate coverage.html
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

##@ Code quality
quality: lint format vet lint-arch test ## Run lint, format, vet, architecture checks and tests
	@echo "All quality checks passed"

# Use the installed formatter and the same gofumpt/goimports rules as lint.
# Formatting must not depend on downloading a tool during workflow execution.
format: ## Format code with golangci-lint (gofumpt and goimports)
	golangci-lint fmt

lint: ## Run golangci-lint
	golangci-lint run

vet: ## Run go vet
	go vet ./...

lint-arch: ## Check architecture constraints
	go-arch-lint check --project-path . --arch-file .go-arch-lint.yml

lint-arch-map: ## Show the component-to-package mapping
	go-arch-lint mapping --project-path . --arch-file .go-arch-lint.yml

fix: ## Apply automatic lint fixes
	golangci-lint run --fix

##@ Distribution
install: build ## Install the binary to /usr/local/bin
	cp $(BINARY_DIR)/$(BINARY_NAME) /usr/local/bin/$(BINARY_NAME)

##@ Dependencies
tidy: ## Tidy Go modules
	go mod tidy

verify: ## Verify Go modules
	go mod verify

##@ Code generation
proto-gen: ## Regenerate Go code from proto/plugin/v1/plugin.proto
	protoc \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		proto/plugin/v1/plugin.proto

##@ Maintenance
clean: ## Remove build and coverage artifacts
	rm -rf $(BINARY_DIR) coverage.out coverage.html
