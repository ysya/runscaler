BINARY_NAME := runner
VERSION     := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT      := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE  := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS     := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(BUILD_DATE)
GOFLAGS     := -trimpath

PLATFORMS := \
	linux/amd64 \
	linux/arm64 \
	darwin/amd64 \
	darwin/arm64

.PHONY: build clean test all dev release help windows-preview

## dev: Run locally with debug logging (requires config.toml)
dev:
	go run ./cmd/runner run --log-level debug

## build: Build for current platform
build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BINARY_NAME) ./cmd/runner

## test: Run tests
test:
	go test -v ./...

## all: Build for all platforms into dist/
all: clean $(PLATFORMS)

$(PLATFORMS):
	$(eval OS := $(word 1,$(subst /, ,$@)))
	$(eval ARCH := $(word 2,$(subst /, ,$@)))
	@echo "Building $(OS)/$(ARCH)..."
	@mkdir -p dist
	CGO_ENABLED=0 GOOS=$(OS) GOARCH=$(ARCH) go build \
		$(GOFLAGS) -ldflags "$(LDFLAGS)" \
		-o dist/$(BINARY_NAME)-$(OS)-$(ARCH) ./cmd/runner

## windows-preview: Package the Windows x64 foreground runner and Hyper-V image recipe
windows-preview:
	@mkdir -p dist/windows-amd64
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build \
		$(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/windows-amd64/runner.exe ./cmd/runner
	zip -qj - dist/windows-amd64/runner.exe LICENSE \
		$(addprefix images/actions-runner-windows/,Dockerfile .dockerignore Install-Runner.ps1 Test-Runner.ps1 Test-HyperV.ps1 config.example.toml README.md README.zh-TW.md) \
		> dist/runner-windows-amd64-preview.zip

## clean: Remove build artifacts
clean:
	rm -rf dist/ $(BINARY_NAME)

## release: Interactive release — pick version, tag, and push
release:
	@sh scripts/release.sh

## help: Show this help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //' | column -t -s ':'
