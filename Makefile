.PHONY: build server client run dev clean front admin test lint cf-assets cf-test

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS  = -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

# Build both distributable artifacts. The client is pure Go and does not need
# frontend assets or SQLite headers. The server embeds the built SPAs.
build: client server

client:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o aota ./cmd/aota

server: front admin
	@mkdir -p bin
	CGO_ENABLED=1 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/aota-server ./cmd/server

# Build frontend only
front:
	cd web/front && npm ci && npm run build

admin:
	cd web/admin && npm ci && npm run build

cf-assets: front admin
	node deploy/cloudflare/scripts/prepare-assets.mjs

cf-test:
	node --test deploy/cloudflare/src/test/*.test.ts

run: server
	./bin/aota-server

dev:
	go run ./cmd/server

lint:
	@unformatted=$$(gofmt -l cmd internal skills); if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi
	go vet ./...

test:
	go vet ./...
	go test ./...

clean:
	rm -f aota bin/aota-server
	rm -rf internal/web/dist
