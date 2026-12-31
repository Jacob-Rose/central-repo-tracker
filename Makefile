VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Version=$(VERSION) -X github.com/Jacob-Rose/central-repo-tracker/internal/version.Commit=$(COMMIT)

.PHONY: all build test vet fmt cross clean docker up down run-server release hooks prune-worktrees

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

# Promote main to stable and tag it: make release V=v1.2.3
# Fast-forwards origin/stable to the current main commit (refused if stable
# has diverged) and pushes the tag in the same atomic push. CI then builds
# the :stable/:latest/:<version> images and the GitHub release that agents
# update from. Tags not on stable are refused by CI.
release:
	@case "$(V)" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "usage: make release V=v1.2.3" >&2; exit 1 ;; esac
	@test -z "$$(git status --porcelain)" || { echo "working tree not clean" >&2; exit 1; }
	@test "$$(git rev-parse --abbrev-ref HEAD)" = main || { echo "release from main" >&2; exit 1; }
	git fetch origin
	@test "$$(git rev-parse HEAD)" = "$$(git rev-parse origin/main)" || { echo "HEAD isn't origin/main: push (and let CI pass) first" >&2; exit 1; }
	go test ./...
	git tag -a $(V) -m "$(V)"
	git push --atomic origin HEAD:refs/heads/stable refs/tags/$(V) || { git tag -d $(V); exit 1; }

# List agent worktrees once their work is on main, or remove them if this clone
# has `git config repo-tracker.pruneWorktrees true`: installs hooks that
# run scripts/prune-merged-worktrees.sh whenever main moves (post-commit,
# post-merge: commit, cherry-pick, merge, pull, when the checkout is on main)
# and whenever a worktree is created (post-checkout), which also covers
# abandoned ones from deleted chats.
hooks:
	@for h in post-commit post-merge post-checkout; do \
		f="$$(git rev-parse --git-common-dir)/hooks/$$h"; \
		cp scripts/main-hook.sh "$$f" && chmod +x "$$f" && echo "installed $$f"; \
	done

# Remove landed and abandoned worktrees now (N=1 only lists them).
prune-worktrees:
	@scripts/prune-merged-worktrees.sh $(if $(N),-n,-f)
