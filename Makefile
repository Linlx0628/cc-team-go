GO ?= go
BIN_DIR ?= bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X 'cc-team-go/internal/version.Version=$(VERSION)' \
           -X 'cc-team-go/internal/version.Commit=$(COMMIT)' \
           -X 'cc-team-go/internal/version.BuildDate=$(BUILD_DATE)'

.PHONY: all bootstrap build test vet fmt fmt-check lint run clean docker

all: build

bootstrap:
	$(GO) mod download

bandwidth: build
	./scripts/bandwidth-test.sh -n 30 -c 6

build:
	mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/cc-team ./cmd/cc-team
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/gateway ./cmd/gateway
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/admin ./cmd/admin
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/worker ./cmd/worker
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/review-worker ./cmd/review-worker
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/cc-etl ./cmd/cc-etl
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/cc-load ./cmd/cc-load

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

fmt-check:
	@files="$$(gofmt -l .)"; if [ -n "$$files" ]; then echo "gofmt required for:"; echo "$$files"; exit 1; fi

lint: fmt-check vet

run:
	$(GO) run ./cmd/cc-team

clean:
	rm -rf $(BIN_DIR)

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE) -t cc-team:$(VERSION) .
