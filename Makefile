VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Version=$(VERSION) -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Commit=$(COMMIT)

.PHONY: all build test vet fmt cross clean docker up down run-server

all: fmt vet test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/rt ./cmd/rt
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/rtd ./cmd/rtd

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

# Verify every shipped target builds without cgo.
cross:
	@for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
		echo "build $$t"; \
		GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/rt || exit 1; \
		GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/rtd || exit 1; \
	done

run-server: build
	RT_DATA=./data RT_ADMIN_PASSWORD=dev ./bin/rtd

docker:
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t repo-tracker .

up:
	docker compose -f deploy/docker-compose.yml up -d --build

down:
	docker compose -f deploy/docker-compose.yml down

clean:
	rm -rf bin dist
