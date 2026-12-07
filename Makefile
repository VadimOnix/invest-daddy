BINARY=bin/tinvest-mcp
BYBIT_RUNNER=bin/bybit-runner
BYBIT_BOOTSTRAP=bin/bybit-bootstrap

.PHONY: build build-all test test-race lint clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BINARY) ./cmd/tinvest-mcp
build-all: build
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BYBIT_RUNNER) ./cmd/bybit-runner
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BYBIT_BOOTSTRAP) ./cmd/bybit-bootstrap
test:
	go test ./...
test-race:
	go test -race ./...
	python3 -m unittest discover -s scripts/bybit-bot -p "test_*.py" -v
lint:
	go vet ./...
	staticcheck ./... || true
clean:
	rm -rf bin
