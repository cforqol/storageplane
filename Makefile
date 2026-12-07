VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG     := github.com/cforqol/storageplane/internal/version
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT)

.PHONY: build test cover lint vet docker clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/storageplane-gateway ./cmd/storageplane
test:
	go test -race ./...
cover:
	go test -race -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1
vet:
	go vet ./...
lint:
	golangci-lint run
docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t storageplane:dev .
clean:
	rm -rf bin coverage.out
