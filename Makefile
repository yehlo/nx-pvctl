.PHONY: help build build-linux-amd64 build-linux-arm64 build-darwin-amd64 build-darwin-arm64 \
        build-all install test test-coverage lint fmt vet clean deps verify all \
        docker-build docker-push docker-build-latest docker-push-latest

# ─── Variables ────────────────────────────────────────────────────────────────

BINARY_NAME  = nx-pvctl
GO           = go
DOCKER       = docker
GOLANGCI_LINT = golangci-lint

# Build variables
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT      = $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_TIME  = $(shell date -u '+%Y-%m-%d_%H:%M:%S')
LDFLAGS     = -ldflags "-w -s \
              -X main.Version=$(VERSION) \
              -X main.Commit=$(COMMIT) \
              -X main.BuildTime=$(BUILD_TIME)"

# Docker variables
DOCKER_IMAGE ?= nx-pvctl
BRANCH_NAME  ?= $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null | sed 's/\//-/g' || echo "unknown")
DOCKER_TAG   ?= $(BRANCH_NAME)

# ─── Help ─────────────────────────────────────────────────────────────────────

help: ## Show this help message
	@echo 'Usage: make [target]'
	@echo ''
	@echo 'Available targets:'
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "  %-24s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ─── Build ────────────────────────────────────────────────────────────────────

build: ## Build binary for the current platform
	@echo "Building $(BINARY_NAME) $(VERSION)..."
	$(GO) build $(LDFLAGS) -o $(BINARY_NAME) .
	@echo "Done: ./$(BINARY_NAME)"

build-linux-amd64: ## Build Linux amd64 binary
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 $(GO) build $(LDFLAGS) -o $(BINARY_NAME)-linux-amd64 .

build-linux-arm64: ## Build Linux arm64 binary
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build $(LDFLAGS) -o $(BINARY_NAME)-linux-arm64 .

build-darwin-amd64: ## Build macOS amd64 binary
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 $(GO) build $(LDFLAGS) -o $(BINARY_NAME)-darwin-amd64 .

build-darwin-arm64: ## Build macOS arm64 binary (Apple Silicon)
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 $(GO) build $(LDFLAGS) -o $(BINARY_NAME)-darwin-arm64 .

build-all: ## Build binaries for all platforms
	@$(MAKE) build-linux-amd64
	@$(MAKE) build-linux-arm64
	@$(MAKE) build-darwin-amd64
	@$(MAKE) build-darwin-arm64
	@echo "All platform binaries built"

install: build ## Build and install to GOPATH/bin
	@echo "Installing $(BINARY_NAME) to $(shell go env GOPATH)/bin/..."
	$(GO) install $(LDFLAGS) .
	@echo "Installed: $(shell go env GOPATH)/bin/$(BINARY_NAME)"

# ─── Test / Quality ───────────────────────────────────────────────────────────

test: ## Run tests
	$(GO) test -v -race -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out

test-coverage: test ## Run tests and open HTML coverage report
	$(GO) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

lint: ## Run golangci-lint
	$(GOLANGCI_LINT) run --timeout 5m

fmt: ## Format code (go fmt + goimports)
	$(GO) fmt ./...
	goimports -w .

vet: ## Run go vet
	$(GO) vet ./...

verify: lint vet test ## Run all checks (lint + vet + test)

# ─── Dependencies ─────────────────────────────────────────────────────────────

deps: ## Tidy and download Go modules
	$(GO) mod download
	$(GO) mod tidy

# ─── Docker ───────────────────────────────────────────────────────────────────
# The Docker image packages the binary for running nx-pvctl in a container,
# which is useful for users without a local Go toolchain or for future
# in-cluster execution support.

docker-build: ## Build Docker image (tag: branch name)
	$(DOCKER) build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg BUILD_TIME=$(BUILD_TIME) \
		-t $(DOCKER_IMAGE):$(DOCKER_TAG) \
		-f Dockerfile .
	@echo "Image: $(DOCKER_IMAGE):$(DOCKER_TAG)"

docker-push: docker-build ## Build and push Docker image (tag: branch name)
	$(DOCKER) push $(DOCKER_IMAGE):$(DOCKER_TAG)

docker-build-latest: ## Build Docker image (tag: latest)
	$(DOCKER) build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg BUILD_TIME=$(BUILD_TIME) \
		-t $(DOCKER_IMAGE):latest \
		-f Dockerfile .
	@echo "Image: $(DOCKER_IMAGE):latest"

docker-push-latest: docker-build-latest ## Build and push Docker image (tag: latest)
	$(DOCKER) push $(DOCKER_IMAGE):latest

# ─── Clean ────────────────────────────────────────────────────────────────────

clean: ## Remove build artifacts
	rm -f $(BINARY_NAME) \
	      $(BINARY_NAME)-linux-amd64 \
	      $(BINARY_NAME)-linux-arm64 \
	      $(BINARY_NAME)-darwin-amd64 \
	      $(BINARY_NAME)-darwin-arm64 \
	      coverage.out coverage.html

# ─── Composite ────────────────────────────────────────────────────────────────

all: clean deps verify build ## Full pipeline: clean → deps → verify → build
