BINARY := bin/olytheater-relay
GO ?= go
GOFLAGS ?= -trimpath -ldflags="-s -w"

.PHONY: all build run test test-race vet fmt check clean help

all: build

## build: 编译单二进制（前端页面通过 go:embed 一并打包）
build:
	$(GO) build $(GOFLAGS) -o $(BINARY) ./cmd/relay

## run: 编译并启动服务（默认读取 .env / .dev.vars）
run: build
	./$(BINARY)

## test: 运行全部单元与集成测试
test:
	$(GO) test ./...

## test-race: 启用竞态检测运行测试
test-race:
	$(GO) test -race ./...

## vet: 静态检查
vet:
	$(GO) vet ./...

## fmt: 格式化 Go 代码
fmt:
	gofmt -w .

## check: 格式检查 + vet + 测试
check: vet test

## clean: 删除构建产物
clean:
	rm -rf bin

## help: 显示可用命令
help:
	@awk 'BEGIN {FS = ":.*## "} /^## / {sub(/^## /, ""); print}' $(MAKEFILE_LIST)
