.PHONY: build test vet e2e install clean

PREFIX ?= $(HOME)/.local
SYSTEMD_USER_DIR ?= $(HOME)/.config/systemd/user
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/Stinger911/iSync/internal/cli.Version=$(VERSION)

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/isync ./cmd/isync
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/isyncd ./cmd/isyncd

test:
	go test ./... -race -cover

vet:
	go vet ./...

# Real binaries against a local fake of Apple's API; runs the daemon as a
# systemd user unit when one is available.
e2e:
	./scripts/e2e.sh

install:
	./scripts/install.sh --prefix "$(PREFIX)" --systemd-dir "$(SYSTEMD_USER_DIR)"

clean:
	rm -rf bin/
