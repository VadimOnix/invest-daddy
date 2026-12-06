BINARY=bin/tinvest-mcp
VERSION?=$(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo "0.1.0")
LDFLAGS=-s -w -X github.com/VadimOnix/invest-daddy/internal/server.Version=$(VERSION)

.PHONY: build test lint clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/tinvest-mcp
test:
	go test -race ./...
lint:
	go vet ./...
	@if command -v staticcheck >/dev/null 2>&1; then staticcheck ./...; fi
clean:
	rm -rf bin
