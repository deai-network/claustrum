# Claustrum — filesystem-allowlist sandbox launcher.
BINARY      := claustrum
PKG         := github.com/deai-network/claustrum
DIST        := dist
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOFLAGS     := -trimpath
LDFLAGS     := -s -w -X main.version=$(VERSION)
PLATFORMS   := linux/amd64 linux/arm64

.DEFAULT_GOAL := help

## help: list targets and tunable variables
help:
	@echo "claustrum — make targets:"
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'
	@echo ""
	@echo "Variables:"
	@echo "  VERSION   release/build version (default: git describe; current: $(VERSION))"
	@echo "  GOARCH    target arch for 'build' (e.g. arm64)"
	@echo "  DIST      output dir for release artifacts (default: $(DIST))"

## build: build a static binary for the host (or GOARCH) into ./$(BINARY)
build:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BINARY) .

## gate: build a static docker-gate for the host (or GOARCH) into ./docker-gate
gate:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o docker-gate ./cmd/docker-gate

## save-cache: build a static save-cache for the host (or GOARCH) into ./save-cache
save-cache:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o save-cache ./cmd/save-cache

## test: run the full test suite
test:
	go test ./...

## fmt: format the code
fmt:
	go fmt ./...

## vet: run go vet
vet:
	go vet ./...

## clean: remove build artifacts
clean:
	rm -rf $(BINARY) docker-gate save-cache $(DIST)

## release: build static binaries for all platforms, checksum, tag, and publish a GitHub release (requires VERSION=vX.Y.Z and gh)
release:
	@test "$(VERSION)" != "dev" || { echo "set VERSION=vX.Y.Z"; exit 2; }
	rm -rf $(DIST) && mkdir -p $(DIST)
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  out=$(DIST)/$(BINARY)-$$os-$$arch; \
	  echo "building $$out"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $$out . || exit 1; \
	done
	cd $(DIST) && sha256sum * > SHA256SUMS
	git tag -a $(VERSION) -m "claustrum $(VERSION)"
	git push origin $(VERSION)
	gh release create $(VERSION) $(DIST)/* --title "claustrum $(VERSION)" --notes "claustrum $(VERSION)"

.PHONY: help build gate save-cache test fmt vet clean release
