SHELL := /bin/bash

BINARY := granola
VERSION ?= dev
# -trimpath keeps the build machine's directory names out of the binary.
BUILDFLAGS := -trimpath -ldflags "-X github.com/kevinngr/granola-cli/internal/version.Version=$(VERSION)"

.PHONY: build install test fmt check cross dist clean

build:
	go build $(BUILDFLAGS) -o bin/$(BINARY) ./cmd/granola

# Installs to $GOBIN (or ~/go/bin).
install:
	go install $(BUILDFLAGS) ./cmd/granola

test:
	go test ./...

fmt:
	gofmt -w cmd internal license.go

check:
	@test -z "$$(gofmt -l cmd internal license.go)" || { echo "gofmt needed:"; gofmt -l cmd internal license.go; exit 1; }
	go vet ./...
	go test ./...

# One binary per platform in dist/.
cross:
	@mkdir -p dist
	@for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do \
		os=$${target%/*}; arch=$${target#*/}; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(BUILDFLAGS) -o dist/$(BINARY)-$$os-$$arch$$ext ./cmd/granola || exit 1; \
	done

# The release files: every binary plus checksums.txt.
dist: clean
	@$(MAKE) --no-print-directory cross
	@cd dist && if command -v sha256sum >/dev/null 2>&1; then sha256sum granola-* > checksums.txt; else shasum -a 256 granola-* > checksums.txt; fi
	@cat dist/checksums.txt

clean:
	rm -rf bin dist
