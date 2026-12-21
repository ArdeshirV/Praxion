# Praxion Build

GO ?= go
VERSION ?= $(shell cat VERSION)
DIST := dist
PLATFORMS := linux/amd64 linux/arm64 windows/amd64 windows/arm64 darwin/amd64 darwin/arm64

.PHONY: build test vet fmt clean dist

build:
	$(GO) build -o $(DIST)/praxion ./cmd/praxion

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -l -w cmd internal

dist: build
	@for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		echo "building $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch $(GO) build -o $(DIST)/$$os-$$arch/praxion ./cmd/praxion || exit 1; \
	done

clean:
	rm -rf $(DIST)
