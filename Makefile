# SPDX-License-Identifier: AGPL-3.0-or-later
# The version is internal/version/VERSION (embedded in the binary); only the commit is injected.
VERSION := $(shell cat internal/version/VERSION)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG     := github.com/cforqol/storageplane/internal/version
LDFLAGS := -s -w -X $(PKG).Commit=$(COMMIT)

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
	docker build --build-arg COMMIT=$(COMMIT) -t storageplane:$(subst +,-,$(VERSION)) .
clean:
	rm -rf bin coverage.out
