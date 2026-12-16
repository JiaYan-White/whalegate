# whalegate developer shortcuts. Every target works with a standard Go install
# on PATH; sourcing scripts/env.sh is optional (see that file).
#
#   make build       compile all packages
#   make test        run tests
#   make cover       tests with coverage
#   make run         run headless in the foreground
#   make release     build a release binary into $(RELEASE_DIR)
#   make check       build + vet + test

SHELL := /bin/bash

# Version stamped into -version and the console.
VERSION ?= 0.3.2
# Release output. Override for CI or a different layout.
RELEASE_DIR ?= ../../whalegate-release

GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)
EXE :=
ifeq ($(GOOS),windows)
EXE := .exe
endif
BIN := $(RELEASE_DIR)/whalegate$(EXE)

# Release flags. A Windows build is a GUI-subsystem executable: double-clicking
# it opens the WebView2 application window, not a stray console window. The
# binary still attaches to a parent console for -headless/-version.
LDFLAGS := -s -w -X main.version=$(VERSION) -X whalegate/internal/gateway.Version=$(VERSION)
ifeq ($(GOOS),windows)
LDFLAGS += -H windowsgui
endif

.PHONY: build test cover run release check vet fmt clean

build:
	go build ./...

vet:
	go vet ./...

test:
	go test ./...

cover:
	go test -cover ./...

check: build vet test
	@echo "✅ all good"

run:
	go run ./cmd/gateway -headless -config config.yaml

fmt:
	gofmt -l -w ./cmd ./internal

clean:
	go clean -cache -testcache

# Build a release binary. ldflags stamps both version variables: main.version
# for -version, gateway.Version for the console. -s -w strips symbols.
release:
	@mkdir -p $(RELEASE_DIR)
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 \
		go build -trimpath -ldflags "$(LDFLAGS)" \
		-o $(BIN) ./cmd/gateway
	@ls -lh $(BIN)
ifeq ($(GOOS),$(shell go env GOOS))
	@$(BIN) -version
endif
