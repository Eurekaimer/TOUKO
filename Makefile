GO ?= go
BIN_DIR ?= bin
VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || printf unknown)
GOFLAGS ?= -trimpath -buildvcs=false
COMMON_LDFLAGS ?= -s -w \
	-X github.com/Eurekaimer/TOUKO/internal/buildinfo.Version=$(VERSION) \
	-X github.com/Eurekaimer/TOUKO/internal/buildinfo.Commit=$(COMMIT)
DESKTOP_LDFLAGS ?= $(COMMON_LDFLAGS) \
	-X github.com/egoist/mygo.production=1 \
	-X github.com/egoist/mygo.packageName=TOUKO \
	-X github.com/egoist/mygo.packageVersion=$(VERSION) \
	-X github.com/egoist/mygo.packageIdentifier=com.eurekaimer.touko

.PHONY: all cli browser desktop clean

all: cli browser desktop

# Command line tool; also retains `touko serve` for compatibility.
cli:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -ldflags "$(COMMON_LDFLAGS)" -o $(BIN_DIR)/touko ./cmd/touko

# Pure Go browser mode: no GTK, WebKit or native window dependency.
browser:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -ldflags "$(COMMON_LDFLAGS)" -o $(BIN_DIR)/touko-browser ./apps/browser

# Native desktop window through MyGo; needs the system WebView at runtime.
desktop:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -tags mygo_noinspector -ldflags "$(DESKTOP_LDFLAGS)" -o $(BIN_DIR)/touko-desktop ./apps/desktop

clean:
	rm -rf $(BIN_DIR)
