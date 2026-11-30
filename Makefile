VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -s -w -X github.com/iam-mkd/WorldTree/internal/cli.version=$(VERSION) -X github.com/iam-mkd/WorldTree/internal/cli.commit=$(COMMIT)

.PHONY: build test lint integration

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/worldtree ./cmd/worldtree

test:
	go test ./...

# Real Docker, no fakes: needs a running daemon and Compose >= 2.24; pulls and builds images.
integration:
	go test -tags integration -count=1 -v -timeout 25m ./internal/world/

# staticcheck is built with the module's toolchain; with GOTOOLCHAIN=auto go may pick an older
# one that cannot type-check this stdlib ("unknown field rfd in struct literal").
lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "gofmt needed" && exit 1)
	go vet -tags integration ./...
	GOTOOLCHAIN=$$(go env GOVERSION) go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -tags integration ./...
