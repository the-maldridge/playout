GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)
BIN := bin

# The player must never link these; see AGENTS.md, "CGo boundary".
PLAYER_FORBIDDEN := the-maldridge/webapp|gorm\.io|sqlite

# The player is CGo-free, so it cross-compiles; the controller links SQLite
# through CGo and is built for the host (cross-compiling it needs a C
# toolchain for the target).
# linux/arm is armv7 hard-float (GOARM=7), named player-linux-armv7.
PLAYER_PLATFORMS := linux/amd64 linux/arm64 linux/arm

.PHONY: all fmt vet build build-controller build-player-all test player-nocgo run-controller clean

all: fmt vet build test player-nocgo

fmt:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	CGO_ENABLED=1 $(GO) vet ./...

build:
	CGO_ENABLED=1 $(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/controller ./cmd/controller
	CGO_ENABLED=0 $(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/player ./cmd/player
	CGO_ENABLED=0 $(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/fakeplayer ./cmd/fakeplayer

build-controller:
	CGO_ENABLED=1 $(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/controller ./cmd/controller

# bin/player-<os>-<arch> for each of PLAYER_PLATFORMS.
build-player-all:
	@set -e; for p in $(PLAYER_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; name=$$arch; \
		if [ "$$arch" = arm ]; then name=armv7; fi; \
		echo "player $$os/$$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch GOARM=7 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/player-$$os-$$name ./cmd/player; \
	done

test:
	CGO_ENABLED=1 $(GO) test -count=1 ./...

player-nocgo:
	CGO_ENABLED=0 $(GO) build -o /dev/null ./cmd/player
	CGO_ENABLED=0 $(GO) build -o /dev/null ./cmd/fakeplayer
	@if CGO_ENABLED=0 $(GO) list -deps ./cmd/player ./cmd/fakeplayer | grep -E '$(PLAYER_FORBIDDEN)'; then \
		echo "player-nocgo: the player links a forbidden package (above)"; exit 1; fi
	@nonstd=$$(CGO_ENABLED=0 $(GO) list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/proto | grep -vx 'github.com/the-maldridge/playout/internal/proto'); \
		if [ -n "$$nonstd" ]; then echo "player-nocgo: internal/proto imports non-stdlib packages:"; echo "$$nonstd"; exit 1; fi

# Development run: debug mode (plain-HTTP cookies, verbose errors) and data
# under ./data. Set PLAYOUT_BOOTSTRAP_IDENTITY/PASSWORD on first run.
run-controller:
	PLAYOUT_DEBUG=true CGO_ENABLED=1 $(GO) run ./cmd/controller

clean:
	rm -rf $(BIN)
