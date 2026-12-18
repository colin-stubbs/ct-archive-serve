.PHONY: help test coverage test-extended fuzz lint security security-trivy security-govulncheck security-image build-ct-archive-serve build-container build-container-multi build clean

# Configuration for local builds
IMAGE_NAME ?= colin-stubbs/ct-archive-serve
DOCKER_HUB_IMAGE_NAME ?= colinstubbs/ct-archive-serve
TAG ?= latest
REGISTRY ?= ghcr.io
REGISTRY_IMAGE ?= $(REGISTRY)/$(IMAGE_NAME)

BIN_DIR ?= bin

# Version baked into the binary (ct-archive-serve -version)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)

help:
	@echo "Targets:"
	@echo "  test                  Run unit tests"
	@echo "  coverage              Run unit tests with -race and print per-function coverage (coverage.out, coverage.html)"
	@echo "  test-extended         Run end-to-end tests: ct-archive-serve containers on a Garage S3 backend (needs docker compose)"
	@echo "  lint                  Run golangci-lint"
	@echo "  fuzz                  Run each fuzz target for FUZZTIME (default 30s)"
	@echo "  security              Run govulncheck and trivy on the source tree (both must be installed)"
	@echo "  security-image        Build the container image and scan it with trivy"
	@echo "  build                 Build ct-archive-serve binary"
	@echo "  build-container       Build Docker image"
	@echo "  build-container-multi Build multi-platform Docker image"
	@echo "  clean                 Clean up build artifacts"

clean:
	@echo "🧹 Cleaning up build artifacts..."
	rm -fv ./ct-archive-serve
	rm -fv ./bin/ct-archive-serve
	@echo "✅ Build artifacts cleaned up"

test:
	go test -v ./... 1>test.log 2>&1
	cat test.log

force-test:
	go test -v -count=1 ./... 1>test.log 2>&1
	cat test.log

coverage:
	go test -race -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out
	go tool cover -html=coverage.out -o coverage.html

# End-to-end tests against real containers: Garage (S3) holding a sample
# archive part, and ct-archive-serve on the S3 backend with gzip data tiles on
# and off. See tests/extended/run.sh (KEEP=1 leaves the containers running).
test-extended:
	tests/extended/run.sh

lint:
	golangci-lint run ./...

# Security scanning
security: security-trivy security-govulncheck

security-trivy:
	@echo "Running trivy security scan..."
	@if command -v trivy >/dev/null 2>&1; then \
		trivy fs --scanners vuln,misconfig,secret .; \
	else \
		echo "trivy not found."; \
		exit 1; \
	fi

security-govulncheck:
	@echo "Running govulncheck security scan..."
	@if command -v govulncheck >/dev/null 2>&1; then \
		govulncheck -show verbose ./...; \
	else \
		echo "govulncheck not found."; \
		exit 1; \
	fi

# Build the runtime image and scan its OS packages and Go binary. Fails on
# fixable HIGH/CRITICAL findings, as the image workflow does.
SCAN_IMAGE ?= ct-archive-serve:scan
security-image:
	@command -v trivy >/dev/null 2>&1 || { echo "trivy not found."; exit 1; }
	docker build -t $(SCAN_IMAGE) .
	trivy image --scanners vuln,secret,misconfig --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1 $(SCAN_IMAGE)

# Fuzzing: each target runs for FUZZTIME. Crashers are written to
# internal/ct-archive-serve/testdata/fuzz/ and become regression tests.
FUZZTIME ?= 30s
FUZZ_TARGETS = FuzzParseRoute FuzzLoadPartIndex FuzzZipReaderEntries
fuzz:
	@for f in $(FUZZ_TARGETS); do \
		echo "Fuzzing $$f for $(FUZZTIME)..."; \
		go test -run '^$$' -fuzz "^$$f$$" -fuzztime $(FUZZTIME) ./internal/ct-archive-serve/ || exit 1; \
	done

# Code quality check (combines linting and security)
quality: lint security
	@echo "✅ Code quality check completed"

# Install development tools
install-tools:
	@echo "🔧 Installing development tools..."
	@if command -v brew >/dev/null 2>&1; then \
		brew install hadolint trivy golangci-lint govulncheck; \
	elif command -v apt-get >/dev/null 2>&1; then \
		sudo apt-get update && sudo apt-get install -y hadolint trivy govulncheck; \
		curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b $$(go env GOPATH)/bin v2.10.1; \
	else \
		echo "⚠️  Package manager not supported, please install manually:"; \
		echo "  - golangci-lint: https://github.com/golangci/golangci-lint"; \
		echo "  - hadolint: https://github.com/hadolint/hadolint"; \
		echo "  - trivy: https://github.com/aquasecurity/trivy"; \
		echo "  - govulncheck: https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck"; \
	fi
	@echo "✅ Tools installation completed"
  
build-ct-archive-serve:
	@mkdir -p "$(BIN_DIR)"
	go build -ldflags "-X main.version=$(VERSION)" -o "$(BIN_DIR)/ct-archive-serve" ./cmd/ct-archive-serve

build-container:
	@echo "🔨 Building Docker image..."
	docker compose build
	@echo "✅ Build completed"

build-container-multi:
	@echo "🔨 Building multi-platform Docker image..."
	docker buildx create --use --name multi-builder || true
	docker buildx build --platform linux/amd64,linux/arm64 --build-arg VERSION=$(VERSION) -t $(REGISTRY_IMAGE):$(TAG) --load .
	@echo "✅ Multi-platform build completed"

push-container-docker-hub:
	@echo "📤 Pushing to Docker Hub..."
	docker tag $(REGISTRY_IMAGE):$(TAG) docker.io/$(DOCKER_HUB_IMAGE_NAME):$(TAG)
	docker push docker.io/$(DOCKER_HUB_IMAGE_NAME):$(TAG)
	@echo "✅ Push completed"

# Build commands
build:
	@echo "🔨 Building ct-archive-serve..."
	make build-ct-archive-serve
	@echo "🔨 Building container..."
	make build-container-multi

