BINARY    := niri-cast-indicator
PREFIX    ?= $(HOME)/.local
BINDIR    := $(PREFIX)/bin
CONFIGDIR := $(or $(XDG_CONFIG_HOME),$(HOME)/.config)/niri/cast-indicator
GOLANGCI_LINT_VERSION ?= v2.12.2

.PHONY: build setup vet test lint ci install clean

# Default target.
build:
	go build -o $(BINARY) .

setup:
	curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b "$$(go env GOPATH)/bin" $(GOLANGCI_LINT_VERSION)

vet:
	go vet ./...

test:
	go test ./...

lint:
	golangci-lint run

# Everything CI runs.
ci: build vet test lint

# Install the binary to ~/.local/bin and a default blocklist to the niri
# config dir (without clobbering an existing one).
install: build
	install -Dm755 $(BINARY) $(BINDIR)/$(BINARY)
	@if [ -f "$(CONFIGDIR)/blocklist" ]; then \
		echo "keeping existing $(CONFIGDIR)/blocklist"; \
	else \
		install -Dm644 blocklist "$(CONFIGDIR)/blocklist"; \
		echo "installed default blocklist to $(CONFIGDIR)/blocklist"; \
	fi
	@echo "installed $(BINDIR)/$(BINARY)"

clean:
	rm -f $(BINARY)
