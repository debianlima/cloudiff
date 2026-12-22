GO ?= go
BIN ?= bin/komodo-agent
VERSION ?= 1.0.0-dev

.PHONY: all build build-linux test race vet fmt-check check clean

all: check

build:
	$(GO) build -trimpath -o $(BIN) ./cmd/komodo-agent

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath \
		-ldflags "-s -w -X cloudiff.local/agents/komodo-agent/internal/version.Version=$(VERSION)" \
		-o $(BIN)-linux-amd64 ./cmd/komodo-agent

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt-check:
	@out=$$(gofmt -l cmd internal); \
	if [ -n "$$out" ]; then echo "gofmt required:"; echo "$$out"; exit 1; fi

check: fmt-check vet test build

clean:
	rm -rf bin
