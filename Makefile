# CloudSync Drive —— 构建入口
#
# 本机（Windows）可能没装 make，因此所有目标都只是**转发**到 PowerShell 脚本；
# 真正的构建逻辑只写在 scripts/*.ps1 里，避免 Make 与 PS 两套逻辑漂移。
#
# 用法：
#   make build      # 等价于 pwsh -File scripts/build.ps1
#   make test
#   make bench      # Spike-3 基准（默认 20 万行）

SHELL := /bin/sh
PWSH  := powershell -NoProfile -ExecutionPolicy Bypass -File

GO      ?= go
BIN     ?= dist/cloudsync.exe
PKG     ?= ./...
CGO     ?= 0
VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILDAT ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X github.com/cloudsync/drive/internal/version.Version=$(VERSION) \
           -X github.com/cloudsync/drive/internal/version.Commit=$(COMMIT) \
           -X github.com/cloudsync/drive/internal/version.BuildTime=$(BUILDAT)

.PHONY: all build test lint fmt vet bench clean run tidy ci deps-check

all: fmt vet test build

## build: 编译可执行文件（默认 CGO_ENABLED=0；设 CGO=1 走 cgo 构建）
build:
	$(PWSH) scripts/build.ps1 -Version $(VERSION) -Cgo $(CGO)

## test: 跑全部单测（-race + -count=1）
test:
	CGO_ENABLED=$(CGO) $(GO) test -race -count=1 $(PKG)

## lint: gofmt 检查 + go vet（golangci-lint 可选，未安装则跳过）
lint:
	$(PWSH) scripts/build.ps1 -LintOnly

## fmt: gofmt 格式化
fmt:
	$(GO) fmt $(PKG)

## vet: go vet
vet:
	CGO_ENABLED=$(CGO) $(GO) vet $(PKG)

## bench: Spike-3 存储基准（CSD_BENCH_ROWS 控制行数，默认 200000）
bench:
	$(PWSH) scripts/bench-store.ps1

## run: 前台启动（Ctrl+C 退出）
run:
	CGO_ENABLED=$(CGO) $(GO) run ./cmd/cloudsync

## clean: 清理构建产物
clean:
	$(PWSH) scripts/build.ps1 -Clean

## tidy: 整理依赖
tidy:
	$(GO) mod tidy

## deps-check: 断言核心层不依赖 cgo 包（CI 门禁）
deps-check:
	@$(PWSH) scripts/build.ps1 -DepsCheck

## ci: 本地复现 CI
ci: fmt vet test deps-check build
