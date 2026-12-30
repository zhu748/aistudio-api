GO ?= go
BIN_DIR := bin
GO_PACKAGES := ./cmd/... ./internal/...

.PHONY: all build test vet fmt signer bridge clean

all: build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o "$(BIN_DIR)/aistudio-api" ./cmd/aistudio-api

test:
	$(GO) test -race $(GO_PACKAGES)
	cd proxybridge && $(GO) test -race -mod=readonly -skip '^TestSSTPInteroperability$$' ./...
	cd waa-signer && $(GO) test -race -mod=readonly ./internal/atomicwrite
	cd waa-signer/cmd/waa-signer && $(GO) test -race -mod=readonly listen.go listen_test.go

vet:
	$(GO) vet $(GO_PACKAGES)
	cd proxybridge && $(GO) vet ./...

fmt:
	gofmt -w *.go cmd internal proxybridge waa-signer

signer:
	mkdir -p -- "$(BIN_DIR)"
	cd waa-signer && bash build.sh
	cp -- waa-signer/bin/waa-signer "$(BIN_DIR)/"

bridge:
	mkdir -p -- "$(BIN_DIR)"
	cd proxybridge && CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o bin/aistudio-proxy-bridge .
	cp -- proxybridge/bin/aistudio-proxy-bridge "$(BIN_DIR)/"

clean:
	rm -rf -- "$(BIN_DIR)"
