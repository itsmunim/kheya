.PHONY: build test cover integration bench fmt vet clean docker demo-seed demo-run demo-clean

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/itsmunim/kheya/internal/app.Version=$(VERSION) -X github.com/itsmunim/kheya/internal/app.Commit=$(COMMIT)

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kheya ./cmd/kheya

test:
	go test ./...

cover:
	go test ./... -coverprofile=coverage.out
	@go tool cover -func=coverage.out | tail -1
	@python3 scripts/coverage-badge.py "$$(go tool cover -func=coverage.out | awk '/^total:/ {print $$3}')" docs/coverage.svg

integration:
	go test -tags=integration -count=1 -v ./internal/integration

bench:
	go test ./internal/... -run '^$$' -bench . -benchmem -benchtime=100x

demo-seed:
	node examples/local/seed.mjs

demo-run:
	set -a; . ./.env; set +a; ./bin/kheya -config .local/config.json

demo-clean:
	node examples/local/seed.mjs --delete

fmt:
	gofmt -w cmd internal

vet:
	go vet ./...

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t kheya:$(VERSION) .

clean:
	rm -rf bin coverage.out
