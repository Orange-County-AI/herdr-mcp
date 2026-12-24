GOFILES = cmd/herdr-mcp/*.go internal/*/*.go

.PHONY: setup fmt fmt-check test build check

setup:
	scripts/setup.sh

fmt:
	gofmt -w $(GOFILES)

fmt-check:
	test -z "$$(gofmt -l $(GOFILES))"

test:
	go test ./...

build:
	go build -o herdr-mcp ./cmd/herdr-mcp

check: fmt-check
	go vet ./...
	go test ./...
