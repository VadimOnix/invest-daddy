BINARY=bin/tinvest-mcp
BYBIT_RUNNER=bin/bybit-runner
BYBIT_BOOTSTRAP=bin/bybit-bootstrap
VERSION?=$(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo "0.1.0")
LDFLAGS=-s -w -X github.com/VadimOnix/invest-daddy/internal/server.Version=$(VERSION)

.PHONY: build build-all test test-race lint clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/tinvest-mcp
build-all: build
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BYBIT_RUNNER) ./cmd/bybit-runner
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BYBIT_BOOTSTRAP) ./cmd/bybit-bootstrap
test:
	go test -race ./...
test-race:
	go test -race ./...
	python3 -m unittest discover -s scripts/orca-bot -p "test_*.py" -v
	python3 -m unittest discover -s scripts/bybit-bot -p "test_*.py" -v
lint:
	go vet ./...
	@if command -v staticcheck >/dev/null 2>&1; then staticcheck ./...; fi
clean:
	rm -rf bin
