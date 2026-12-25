.PHONY: build test lint run docker docker-up docker-down clean fmt vet help

# ─── Variables ──────────────────────────────────────────────
BINARY_NAME   := gateway
VERSION       := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME    := $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
LDFLAGS       := -ldflags "-s -w -X main.version=$(VERSION) -X main.buildTime=$(BUILD_TIME)"
GO            := go
GOTEST        := $(GO) test
GOVET         := $(GO) vet
GOBUILD       := $(GO) build
DOCKER        := docker
COMPOSE       := docker compose -f deployments/docker-compose.yml

# ─── Default ────────────────────────────────────────────────
help: ## Show this help message
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2}'

# ─── Build ──────────────────────────────────────────────────
build: ## Build the gateway binary
	CGO_ENABLED=0 $(GOBUILD) $(LDFLAGS) -trimpath -o bin/$(BINARY_NAME) ./cmd/gateway

build-linux: ## Cross-compile for Linux (amd64)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -trimpath -o bin/$(BINARY_NAME)-linux-amd64 ./cmd/gateway

# ─── Run ────────────────────────────────────────────────────
run: build ## Build and run the gateway locally
	./bin/$(BINARY_NAME) --config configs/gateway.local.yaml

# ─── Test ───────────────────────────────────────────────────
test: ## Run all tests
	$(GOTEST) -v -race -count=1 ./...

test-cover: ## Run tests with coverage report
	$(GOTEST) -v -race -coverprofile=coverage.out -covermode=atomic ./...
	$(GO) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

bench: ## Run benchmarks
	$(GOTEST) -bench=. -benchmem ./...

# ─── Quality ────────────────────────────────────────────────
fmt: ## Format Go source files
	$(GO) fmt ./...

vet: ## Run Go vet
	$(GOVET) ./...

lint: vet ## Run go vet and check the formatting
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "run: make fmt" && exit 1)
	@echo "Lint checks passed"

# ─── Docker ─────────────────────────────────────────────────
docker: ## Build Docker image
	$(DOCKER) build \
		--build-arg VERSION=$(VERSION) \
		--build-arg BUILD_TIME=$(BUILD_TIME) \
		-f deployments/Dockerfile \
		-t go-api-gateway:$(VERSION) \
		-t go-api-gateway:latest \
		.

docker-up: ## Start all services with docker compose
	$(COMPOSE) up -d --build

docker-down: ## Stop all services
	$(COMPOSE) down

docker-logs: ## Tail docker compose logs
	$(COMPOSE) logs -f

# ─── Clean ──────────────────────────────────────────────────
clean: ## Remove build artifacts
	rm -rf bin/ coverage.out coverage.html
