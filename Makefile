BINARY  := capy2api
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.commit=$(COMMIT) \
	-X main.date=$(DATE)

.PHONY: all build run test vet fmt lint clean cross docker

all: build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/capy2api

run:
	go run ./cmd/capy2api

test:
	go test ./... -race -count=1

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

lint: fmt vet test

clean:
	rm -rf bin

# 交叉编译：单文件、无 CGO，直接扔到目标机器就能跑
cross:
	@mkdir -p bin
	@for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
		os=$${t%/*}; arch=$${t#*/}; ext=""; \
		[ "$$os" = "windows" ] && ext=".exe"; \
		echo "→ $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
			-ldflags "$(LDFLAGS)" -o bin/$(BINARY)-$$os-$$arch$$ext ./cmd/capy2api || exit 1; \
	done

docker:
	docker build -t capy2api:$(VERSION) .
