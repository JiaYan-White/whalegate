# 鲸门 Whalegate

一个跑在本机的多平台大模型网关。客户端只需要认一个本地地址，实际请求由它转给
很多个上游平台（免费额度、官方 API 都有），每个平台有自己的 key 和自己的 URL
命名空间，互不共享。

一句话：**一个进程，多个平台，各用各的 key。**

```
客户端（Codex / DSH / Claude Code / 任意 OpenAI 兼容 SDK）
        │
        │  base_url = http://127.0.0.1:8787/p/<平台名>/v1
        │  api_key  = 该平台自己的本地 key
        ▼
   whalegate（本机 8787）
        ├─ /p/kilo/v1/...        → api.kilo.ai
        ├─ /p/nvidia/v1/...      → integrate.api.nvidia.com
        ├─ /p/ark/v1/...         → ark.cn-beijing.volces.com
        └─ ...
```

## 现在这个目录里有什么

树是从别的地方整体搬过来的，所以最外层多套了一层：

| 路径 | 内容 |
| --- | --- |
| `tool/whalegate/` | **项目本体**（Go 源码、配置、脚本），日常都在这里干活 |
| `tool/whalegate/_codexhome/` | Codex 的临时 HOME，里面是 12-11 那批探测会话的 rollout 日志 |
| `tool/.gopath/` | Go 的模块缓存和编译缓存（离线构建全靠它，别删） |
| `tool/acl-recovery/` | 一次 Windows ACL 修复工具留下的 JSONL 报告 |
| `toolx/probe_toolx.exe` | 单独编译出来的探测小工具 |
| `whalegate-release/` | 发行版：`whalegate.exe`（v0.1.0，15 MB）+ 精简配置 |

> 注意：`scripts/env.sh` 里原来写死了旧路径 `D:\beq\document\tool\.gopath`，
> 搬家后 Go 找不到模块缓存，`go build` 会去联网下载然后超时失败。
> 现在已经改成按脚本自身位置推导，跟着目录走，改哪儿都不怕。

## 它到底能干什么

### 三种客户端协议，进同一个内核

| 入口 | 谁在用 |
| --- | --- |
| `POST /p/<平台>/v1/responses` | Codex、ChatGPT 系 |
| `POST /p/<平台>/v1/messages` | DSH、Claude Code |
| `POST /p/<平台>/v1/chat/completions` | 各类 OpenAI 兼容 SDK |
| `GET /p/<平台>/v1/models` | 列模型 |
| `GET /healthz` | 探活 |

内核是 `internal/ir`：按 **Responses items** 建模，不是按 chat messages。
原因是 Responses 是 chat 的超集——它带 reasoning 条目、加密推理块、`custom`
工具调用（shell / apply_patch），chat 形状的 IR 会把这些默默丢掉。所以 chat 和
Anthropic 都只是薄薄一层适配器。

### 平台类型

- `openai_responses` —— 官方或任何实现了 `/v1/responses` 的中转
- `openai_chat` —— 标准 chat completions，`auth` 可选 `bearer` / `x-api-key` / `none`
- `anthropic` —— Messages API
- 其余一律当**网页会话**平台（`doubao_web`、`workbuddy`），由 recipe 驱动

### 网页会话（B 类）

这类平台没有公开 API，只能走网页前端。这些端点私有、无文档、随时会变，所以
适配器是**数据驱动**的：URL、请求头、请求体全在 recipe 里（YAML），平台改版
只是改配置，不用重新编译。

- 登录助手开一个真浏览器，登录完了把 cookie 抓下来
- cookie 用 **Windows DPAPI** 按当前用户加密后落盘，换个机器或换个用户就是废纸
  （因为这些 cookie 就是账号本身，泄露等于泄露登录）
- 缺失必需 cookie 时，直接报「没登录」，而不是等请求 401

`internal/upstream/web/recipe.go` 里目前内置了 `doubao_web` 和 `workbuddy` 两套。

### 其它实现细节

- **TLS 指纹**：走 `bogdanfinn/tls-client`，用 `profile: chrome_133` 伪装成 Chrome
- **账号池**：一个平台可挂多个上游 key，`strategy: round_robin` 或 `failover`
- **限流**：`max_concurrent_streams` 信号量 + `max_body_bytes`（默认 32 MiB）
- **内存**：`GOMEMLIMIT` 默认压到 220 MiB，长期挂着不涨
- **端口占用**：窗口模式会自动换端口；服务模式按配置报错
- **管理台**：`/api/state`、`/api/logs`、`/api/login`、`/api/logout`、`/api/test`，
  只对 loopback Host 应答，不用平台 key 认证

## 怎么跑

```bash
cd tool/whalegate
source scripts/env.sh        # 必须先做：go 路径 + 模块缓存 + 国内代理

go build ./...               # 编译
go test ./...                # 测试
go run ./cmd/gateway -headless -config config.yaml
```

启动方式（同一个二进制）：

| 命令 | 行为 |
| --- | --- |
| `whalegate.exe` | 开 WebView2 窗口（双击就是这个） |
| `whalegate.exe -headless` | 纯控制台，给终端或服务用 |
| `whalegate.exe -config x.yaml` | 任何 flag 都隐含 headless |
| `whalegate.exe -open` | 不开窗口，用默认浏览器打开控制台 |
| `whalegate.exe -version` | 打印版本 |

控制台默认在 `http://127.0.0.1:8787/`，窗口标题「鲸门 Whalegate」，980×680。

## 配置

- `config.example.yaml` —— 只有两个官方平台的干净示例，适合入门
- `config.yaml` —— 实际在用的那份，挂了 8 个平台（kilo / nvidia / ark / cf /
  openrouter / qianfan / modelscope，智谱那段被注释掉了）
- `whalegate-release/config.yaml` —— 发行版精简配置，3 个平台

上游真 key 一律走环境变量 `${...}`，配置文件里不落明文：

```bash
export NVIDIA_API_KEY=...
export ARK_API_KEY=...
export OPENROUTER_API_KEY=...
export CF_ACCOUNT_ID=...      # Cloudflare 的 account_id 拼在 base_url 里
export CF_API_TOKEN=...
export QIANFAN_API_KEY=...
export MODELSCOPE_API_KEY=...
```

没配环境变量的平台会被标记成 disabled，但依然在列表里可见——不会静默消失。

## 已知状态

- `go build ./...` ✅ 通过
- `go test ./...` ✅ 全绿（config / desktop / gateway / launcher / protocol×2 /
  session / upstream/web 都有测试，`ir`、`upstream`、`webui`、`cmd` 无测试）
- 没有 git 仓库，只有工作区文件
- 发行版 `whalegate-release/whalegate.exe` 是 12-11 20:51 编出来的 v0.1.0，
  比目录里所有 `.go` 源文件都新，可以直接跑
- `config.yaml` 里的域名有些看着不对劲（`open.DeepSeek.cn`、`api.kilo.ai`），
  像是做脱敏处理时替换过，接真上游前得逐条核对

## 目录速查

```
tool/whalegate/
├── cmd/gateway/         入口：flag 解析、窗口/控制台两种启动、失败兜底
├── internal/
│   ├── config/          YAML 读取与校验（唯一真相来源，运行期不回写）
│   ├── ir/              协议中立的内核表示
│   ├── protocol/
│   │   ├── responses/   Responses 编解码（含流式）
│   │   ├── chat/        Chat Completions 编解码
│   │   └── anthropic/   Messages 编解码
│   ├── gateway/         路由 /p/<平台>/、鉴权、限流、管理台 API
│   ├── upstream/        三种 API 适配器 + 账号池 + HTTP doer
│   │   └── web/         网页会话适配器 + recipe 注册表
│   ├── session/         DPAPI 加密的 cookie 保险箱
│   ├── launcher/        拉起浏览器、CDP 抓登录态
│   ├── desktop/         WebView2 原生窗口
│   ├── webui/           内嵌的控制台页面（index.html）
│   └── logbuf/          环形日志缓冲，给 /api/logs 用
├── scripts/env.sh       Go 环境（已修好，跟着目录走）
├── config.yaml          在用的配置
└── config.example.yaml  示例配置
```
