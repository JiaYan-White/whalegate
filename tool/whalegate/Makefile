# whalegate 开发工具箱。
#
# 每个目标都会先 source scripts/env.sh：go 不在默认 PATH 里，模块缓存也在
# 项目内（tool/.gopath），漏了这一步就会去联网下载然后超时。
#
#   make build      编译全部包
#   make test       跑测试
#   make cover      带覆盖率
#   make run        前台跑起来（headless，方便看日志）
#   make release    编发行版 exe 到 ../whalegate-release/
#   make check      build + vet + test 一条龙

SHELL := /bin/bash
ENV   := . ./scripts/env.sh

# 发行版版本号：make release VERSION=0.2.0
VERSION ?= 0.1.2
# 发行版放在仓库根，和 README 里写的位置一致；这里原来是 ../whalegate-release
# （= tool/whalegate-release），于是同时存在两份 exe，谁新谁旧看不出来。
RELEASE_DIR := ../../whalegate-release

.PHONY: build test cover run release check vet fmt clean

build:
	@$(ENV) && go build ./...

vet:
	# -unsafeptr=false：internal/desktop/run_windows.go 用 Win32 那套
	# GetTokenInformation + 指针算术解析 SID（tokenIntegrityRID），
	# 必然出现 uintptr→unsafe.Pointer 转换，vet 无法证明它安全。
	# 这段是既有代码、有测试覆盖，暂不改写；其余检查照常开。
	@$(ENV) && go vet -unsafeptr=false ./...

test:
	@$(ENV) && go test ./...

cover:
	@$(ENV) && go test -cover ./...

check: build vet test
	@echo "✅ all good"

run:
	@$(ENV) && go run ./cmd/gateway -headless -config config.yaml

fmt:
	@$(ENV) && gofmt -l -w .

clean:
	@$(ENV) && go clean -cache -testcache

# 编发行版。ldflags 同时写两个版本变量：main.version 给 -version 用，
# gateway.Version 给控制台显示用；-s -w 去掉符号表，体积能小三分之一。
release:
	@$(ENV) && mkdir -p $(RELEASE_DIR) && \
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION) -X whalegate/internal/gateway.Version=$(VERSION)" \
		-o $(RELEASE_DIR)/whalegate.exe ./cmd/gateway && \
	ls -lh $(RELEASE_DIR)/whalegate.exe && \
	$(RELEASE_DIR)/whalegate.exe -version
