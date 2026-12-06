GO ?= go
BIN_DIR := bin

.PHONY: all build test vet fmt signer bridge clean

all: build

build:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/aistudio-api ./cmd/aistudio-api

test:
	$(GO) test -race ./...
	cd proxybridge && $(GO) test -race -mod=readonly -skip '^TestSSTPInteroperability$$' ./...
	cd waa-signer/cmd/waa-signer && $(GO) test -race -mod=readonly listen.go listen_test.go

vet:
	$(GO) vet ./...
	cd proxybridge && $(GO) vet ./...

fmt:
	gofmt -w cmd internal proxybridge waa-signer

signer:
	mkdir -p $(BIN_DIR)
	cd waa-signer && bash build.sh && cp bin/waa-signer ../$(BIN_DIR)/

bridge:
	mkdir -p $(BIN_DIR)
	cd proxybridge && CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o bin/aistudio-proxy-bridge . && cp bin/aistudio-proxy-bridge ../$(BIN_DIR)/

clean:
	rm -rf $(BIN_DIR)
