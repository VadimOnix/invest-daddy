BINARY=bin/tinvest-mcp
PYTHON ?= $(if $(filter Darwin,$(shell uname -s)),/opt/homebrew/bin/python3,python3)
VERSION?=$(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo "0.1.0")
LDFLAGS=-s -w -X github.com/VadimOnix/invest-daddy/internal/server.Version=$(VERSION)

.PHONY: build build-all test test-race test-python vet lint invariants verify doctor clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/tinvest-mcp
build-all:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ ./cmd/...
test:
	go test -race -count=1 ./...
test-race: test test-python
test-python:
	$(PYTHON) -m unittest discover -s scripts/orca-bot -p "test_*.py"
	$(PYTHON) -m unittest discover -s scripts/bybit-bot -p "test_*.py"
	$(PYTHON) -m unittest scripts/test_check_repo_invariants.py
vet:
	go vet ./...
lint: vet
	@if command -v staticcheck >/dev/null 2>&1; then staticcheck ./...; fi
invariants:
	$(PYTHON) scripts/check_repo_invariants.py
verify: vet test build-all test-python invariants
doctor:
	./scripts/agent_doctor.sh
clean:
	rm -rf bin
