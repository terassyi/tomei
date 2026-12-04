CONTAINER_NAME := tomei-e2e-ubuntu
IMAGE_NAME := tomei-ubuntu:test

# Allow overriding GOARCH via environment variable (default: host architecture)
GOOS ?= linux
GOARCH ?= $(shell go env GOARCH)

# GitHub token: use GITHUB_TOKEN env var, or fall back to `gh auth token`
GITHUB_TOKEN ?= $(shell gh auth token 2>/dev/null)

.PHONY: build up down test clean help

build: ## Build tomei binary and Docker image
	GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o tomei ../cmd/tomei
	docker build --build-context cuemodule=../cuemodule -t $(IMAGE_NAME) -f containers/ubuntu/Dockerfile .

up: ## Start the test container (passes GITHUB_TOKEN for API rate limits)
	docker run -d --name $(CONTAINER_NAME) -e GITHUB_TOKEN=$(GITHUB_TOKEN) $(IMAGE_NAME) sleep infinity

down: ## Stop and remove the test container
	-docker rm -f $(CONTAINER_NAME) 2>/dev/null || true

# Optional Ginkgo focus regex, e.g. GINKGO_FOCUS='Floating Version Refresh'
GINKGO_FOCUS ?=
GINKGO_FOCUS_FLAG := $(if $(GINKGO_FOCUS),-ginkgo.focus='$(GINKGO_FOCUS)')

test: ## Run E2E tests with Ginkgo (container mode)
	TOMEI_E2E_CONTAINER=$(CONTAINER_NAME) go test -tags=e2e -v -timeout 15m ./... -ginkgo.v $(GINKGO_FOCUS_FLAG)

test-native: ## Run E2E tests natively (requires TOMEI_E2E_BINARY)
	TOMEI_E2E_NATIVE=true go test -tags=e2e -v -timeout 15m ./... -ginkgo.v

exec: ## Exec into the test container
	docker exec -it $(CONTAINER_NAME) bash

clean: down ## Clean up build artifacts and Docker image
	rm -f tomei
	-docker rmi $(IMAGE_NAME) 2>/dev/null || true

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

.DEFAULT_GOAL := help
