PLUGIN_ID := cpa-quota-hub
VERSION ?= 0.1.0
GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)

ifeq ($(GOOS),darwin)
  EXT := dylib
else ifeq ($(GOOS),windows)
  EXT := dll
else
  EXT := so
endif

OUT_DIR := dist/$(GOOS)/$(GOARCH)
ARTIFACT := $(OUT_DIR)/$(PLUGIN_ID).$(EXT)

.PHONY: test build package clean

test:
	CGO_ENABLED=1 go test -v -race ./...

build:
	mkdir -p $(OUT_DIR)
	CGO_ENABLED=1 go build -buildmode=c-shared -trimpath -ldflags="-s -w" -o $(ARTIFACT) .
	rm -f $(OUT_DIR)/$(PLUGIN_ID).h

package: build
	mkdir -p dist/release
	(cd $(OUT_DIR) && zip -q ../../release/$(PLUGIN_ID)_$(VERSION)_$(GOOS)_$(GOARCH).zip $(PLUGIN_ID).$(EXT))

clean:
	rm -rf dist
