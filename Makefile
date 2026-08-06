BINARY=bin/tinvest-mcp

.PHONY: build test lint clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BINARY) ./cmd/tinvest-mcp
test:
	go test ./...
lint:
	staticcheck ./... || true
clean:
	rm -rf bin
