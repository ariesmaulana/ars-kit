.PHONY: help build build-linux clean test test-verbose run worker prune install-deps generate swagger lint migrate-up migrate-down migrate-status migrate-create model core verify

# Variables
APP_NAME=ars-kit
MAIN_PATH=src/main.go
BUILD_DIR=bin
LINUX_BINARY=$(BUILD_DIR)/$(APP_NAME)-linux-amd64
MAC_BINARY=$(BUILD_DIR)/$(APP_NAME)-darwin-amd64

# Go parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOMOD=$(GOCMD) mod
GOGENERATE=$(GOCMD) generate

help: ## Show this help message
	@echo 'Usage: make [target]'
	@echo ''
	@echo 'Available targets:'
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-20s %s\n", $$1, $$2}'

install-deps: ## Install Go dependencies
	$(GOMOD) download
	$(GOMOD) tidy

build: ## Build binary for current OS
	@echo "Building for current OS..."
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -ldflags="-s -w" -o $(BUILD_DIR)/$(APP_NAME) $(MAIN_PATH)
	@echo "Binary created at $(BUILD_DIR)/$(APP_NAME)"
	@ls -lh $(BUILD_DIR)/$(APP_NAME)

build-linux: ## Build binary for Linux (Debian/Ubuntu)
	@echo "Building for Linux (amd64)..."
	@mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=amd64 $(GOBUILD) -ldflags="-s -w" -o $(LINUX_BINARY) $(MAIN_PATH)
	@echo "Linux binary created at $(LINUX_BINARY)"
	@ls -lh $(LINUX_BINARY)

build-all: build build-linux ## Build binaries for all platforms

generate: ## Generate code (mocks, etc.)
	$(GOGENERATE) ./...

swagger: ## Generate Swagger documentation
	@echo "Generating Swagger docs..."
	@command -v swag >/dev/null 2>&1 || { echo "Installing swag..."; go install github.com/swaggo/swag/cmd/swag@latest; }
	swag init -g $(MAIN_PATH) -o docs
	@echo "Swagger docs generated in docs/"

test: ## Run tests
	$(GOTEST) ./... -count=1

test-verbose: ## Run tests with verbose output
	$(GOTEST) -v ./... -count=1

test-coverage: ## Run tests with coverage
	$(GOTEST) -v -race -coverprofile=coverage.out -covermode=atomic ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

run: ## Run the HTTP server (worker runs separately: make worker)
	$(GOCMD) run $(MAIN_PATH) serve

worker: ## Run the workflow engine workers
	$(GOCMD) run $(MAIN_PATH) worker

prune: ## Prune expired tokens and old terminal workflow jobs
	$(GOCMD) run $(MAIN_PATH) prune

clean: ## Clean build artifacts
	$(GOCLEAN)
	rm -rf $(BUILD_DIR)
	rm -f coverage.out coverage.html

lint: ## Run golangci-lint
	@command -v golangci-lint >/dev/null 2>&1 || { echo "golangci-lint not installed. Install from https://golangci-lint.run/usage/install/"; exit 1; }
	golangci-lint run ./...

fmt: ## Format code
	$(GOCMD) fmt ./...

vet: ## Run go vet
	$(GOCMD) vet ./...

# --- Verification gates ------------------------------------------------------
# No JVM, no external toolchain. Every gate fails loudly when its input is
# missing and must never report success without producing its own report.
MODEL_DIR=spec/model

model: ## Explicit-state model check of the workflow design (spec/model)
	@test -d "$(MODEL_DIR)" || { echo "model: $(MODEL_DIR) does not exist"; exit 1; }
	$(GOTEST) -tags model ./$(MODEL_DIR)/ -count=1 -v -timeout 120s

core: ## Property tests for the pure core (internal/core), one set per P-ID
	$(GOTEST) ./internal/core/ -count=1 -v

verify: model core test ## Run every verification gate (no gate may be skipped)

migrate-up: ## Apply migrations: make migrate-up [domain]
	go run ./cmd/migrate up $(filter-out $@,$(MAKECMDGOALS))

migrate-down: ## Rollback one version: make migrate-down [domain]
	go run ./cmd/migrate down $(filter-out $@,$(MAKECMDGOALS))

migrate-status: ## Show migration status: make migrate-status [domain]
	go run ./cmd/migrate status $(filter-out $@,$(MAKECMDGOALS))

migrate-create: ## Create migration: make migrate-create <domain> <name>
	go run ./cmd/migrate create $(filter-out $@,$(MAKECMDGOALS))

# Catch-all to swallow positional args passed to migrate-* targets
%:
	@:

.DEFAULT_GOAL := help
