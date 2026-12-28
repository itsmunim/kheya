.PHONY: build test cover integration bench fmt vet clean docker

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/itsmunim/kheya/internal/app.Version=$(VERSION) -X github.com/itsmunim/kheya/internal/app.Commit=$(COMMIT)

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kheya ./cmd/kheya

test:
	go test ./...

cover:
	go test ./internal/... -coverprofile=coverage.out
	go tool cover -func=coverage.out | tail -1

integration:
	go test -tags=integration -count=1 -v ./internal/integration

bench:
	go test ./internal/server -run '^$$' -bench . -benchmem -benchtime=1x

fmt:
	gofmt -w cmd internal

vet:
	go vet ./...

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t kheya:$(VERSION) .

clean:
	rm -rf bin coverage.out
