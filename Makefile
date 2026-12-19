.PHONY: build-web build-broker build-host build-host-headless build-host-windows build-host-macos install-desktop run-broker test test-integration docker-sandbox docker-up fmt clean

HOST_TAGS ?= desktop,production,webkit2_41
WIN_ARCH ?= amd64
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

VER_PKG := github.com/Lenart12/tether-mcp/internal/version
VERSION_LDFLAGS := -X $(VER_PKG).Version=$(VERSION) -X $(VER_PKG).Commit=$(COMMIT) -X $(VER_PKG).Date=$(BUILD_DATE)
LDFLAGS := -s -w $(VERSION_LDFLAGS)
WIN_LDFLAGS := -H windowsgui $(VERSION_LDFLAGS)

build-web:
	cd web && ([ -d node_modules ] || npm ci) && npm run build

build-broker: build-web
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/tether-broker ./cmd/broker

build-host: build-web
	go build -trimpath -tags "$(HOST_TAGS)" -ldflags "$(LDFLAGS)" -o bin/tether-host ./cmd/host

build-host-headless: build-web
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/tether-host-headless ./cmd/host

build-host-windows: build-web
	CGO_ENABLED=0 GOOS=windows GOARCH=$(WIN_ARCH) go build -trimpath -tags "desktop,production" -ldflags "$(WIN_LDFLAGS)" -o bin/tether-host.exe ./cmd/host

build-host-macos: build-web
	CGO_LDFLAGS="-framework UniformTypeIdentifiers" go build -trimpath -tags "desktop,production" -ldflags "$(LDFLAGS)" -o bin/tether-host ./cmd/host

install-desktop: build-host
	./bin/tether-host --install-desktop

run-broker: build-web
	go run ./cmd/broker

test:
	go test -race -tags "$(HOST_TAGS)" ./...

test-integration:
	TETHER_DOCKER_INTEGRATION=1 go test -v -race ./internal/sandbox/...

docker-sandbox:
	docker build -f deploy/Dockerfile.sandbox -t tether-sandbox:latest .

docker-up: docker-sandbox
	docker compose -f deploy/docker-compose.yml --env-file .env up --build -d

fmt:
	gofmt -s -w .

clean:
	rm -rf bin/ dist/
