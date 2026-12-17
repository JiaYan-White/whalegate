# 鲸门 Whalegate

一个跑在本机的多平台大模型网关。客户端只需要认一个本地地址，实际请求由它转给
多个上游平台（官方 API、兼容 API、网页会话都有），每个平台有自己的凭据和自己的
URL 命名空间，互不共享。

一句话：**一个进程，多个平台，各用各的 key。**

```
客户端（Codex / Claude Code / DSH / 任意 OpenAI 兼容 SDK）
        │
        │  单平台：base_url = http://127.0.0.1:8787/p/<平台名>/v1
        │  聚合：  base_url = http://127.0.0.1:8787/auto/v1
        │  api_key  = 该平台（或 auto）自己的本地 key
        ▼
   whalegate（本机 8787）
        ├─ /p/kilo/v1/...        → api.kilo.ai
        ├─ /p/nvidia/v1/...      → integrate.api.nvidia.com
        ├─ /p/workbuddy/v1/...   → WorkBuddy（OAuth 账号授权 + 直连对话）
        ├─ /auto/v1/...          → 按模型挑健康平台，首个事件前可跨平台切换
        └─ ...
```

## 特性

- **三种客户端协议，一个内核**：OpenAI Responses（Codex）、Anthropic Messages
  （Claude Code、DSH）、OpenAI Chat Completions（各类 SDK）。
- **五类上游**：OpenAI Responses、OpenAI Chat、Anthropic Messages、recipe 驱动的
  网页会话、WorkBuddy 专用适配器（OAuth 直连 + ACP 兜底）。
- **平台隔离**：平台 key、本地 key、并发、限流、健康冷却都按平台独立计算。
- **聚合路由**：`/auto/v1` 按模型挑选健康平台；流式请求在首个事件前失败会自动
  换下一个平台。
- **网页登录态**：控制台拉起真浏览器完成登录，cookie 或 OAuth 令牌加密存入本机
  vault；客户端永远拿不到上游凭据。
- **控制台**：平台状态、登录管理、模型发现、请求日志、用量统计、本地 key 签发，
  全部在同一个本机页面完成。

## 下载 Windows 版

不想装 Go 的话直接用发行版：从仓库的 [Releases](https://github.com/JiaYan-White/whategate/releases)
下载 `whalegate.exe`（或 `whalegate-<版本>-windows-amd64.exe`），放到一个空目录，
把 `config.example.yaml` 复制成 `config.yaml` 并填好平台 key，双击即可。

sha256 由 `make release` 旁边的校验信息给出；更新版本后以 Release 页的摘要为准。
验证解压/下载来的二进制只应在隔离目录里做，别在当前目录直接运行陌生脚本。

## 快速开始

需要 Go 1.27+。Windows 上额外支持 WebView2 窗口；其它平台用 `-headless`。

```bash
cd tool/whalegate

go build ./...
go test ./...

cp config.example.yaml config.yaml
# 编辑 config.yaml：至少启用一个平台，并把上游 key 放进环境变量
go run ./cmd/gateway -headless -config config.yaml
```

打开 `http://127.0.0.1:8787/` 就是控制台。

`scripts/env.sh` 只是 Git Bash / WSL 的可选辅助脚本，用来在 `go` 不在 PATH 时
找一个 Go 安装，或把模块缓存放进仓库（`WHALEGATE_LOCAL_GOPATH=1`）。普通安装
不需要它。

### 启动方式（同一个二进制）

| 命令 | 行为 |
| --- | --- |
| `whalegate.exe` | 打开 WebView2 窗口（双击就是这个） |
| `whalegate.exe -headless` | 纯控制台，给终端或服务用 |
| `whalegate.exe -config x.yaml` | 任何 flag 都隐含 headless |
| `whalegate.exe -open` | 不开窗口，用默认浏览器打开控制台 |
| `whalegate.exe -version` | 打印版本 |

控制台默认在 `http://127.0.0.1:8787/`，窗口标题「鲸门 Whalegate」，默认
1180×760；窗口按系统 DPI 缩放并自动收进屏幕工作区。

## 客户端配置

单平台（示例：Kilo）：

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8787/p/kilo/v1
export OPENAI_API_KEY=sk-local-kilo
```

聚合路由：

```bash
export OPENAI_BASE_URL=http://127.0.0.1:8787/auto/v1
export OPENAI_API_KEY=sk-local-auto
```

Codex 走 Responses，Claude Code / DSH 走 Anthropic Messages，其余 SDK 用 Chat
Completions；三者可以指向同一个平台名，网关负责在协议之间转换。

## 平台类型

| `type` | 用途 |
| --- | --- |
| `openai_responses` | 官方或任何实现 `/v1/responses` 的中转 |
| `openai_chat` | 标准 Chat Completions；`auth` 可选 `bearer` / `x-api-key` / `none` |
| `anthropic` | Anthropic Messages API |
| `doubao_web` | 豆包网页会话（recipe，尚未在活站验证） |
| `workbuddy` | WorkBuddy 专用适配器：OAuth 授权 + 直连 Chat Completions，保留 ACP 兜底 |

`base_url` 末尾写不写 `/v1` 都可以：适配器会避免拼成 `/v1/v1`。

### 网页会话与登录

这类平台没有公开 API，只能走网页前端。控制台点「登录」会拉起真浏览器；完成
登录后回到控制台保存 cookie。cookie 用 Windows DPAPI 按当前用户加密后落盘，
换机器或换用户都无法解密。非 Windows 构建使用明确标注的明文 fallback，只适合
开发或 CI。WorkBuddy 是例外：默认走 OAuth 账号授权，令牌同样加密保存，详见下一节。

- 缺失登录态时返回 `401 login_required`，而不是等上游 401。
- 登录过期返回 `401 login_expired`。
- 控制台的「测试」会先做一次轻量探测，再发真实请求。
- 上游凭据只留在网关进程内，控制台页面和客户端都拿不到。

> 网页会话的使用受各平台服务条款约束。本项目不提供账号、不绕过登录、不破解
> 付费限制；用户使用自己已经合法获得的登录态，并自行承担风险。

### WorkBuddy

WorkBuddy 默认使用官方客户端的 OAuth 设备授权，然后直连 Chat Completions：

1. `POST {base}/v2/plugin/auth/state?platform=CLI` 取 `state` 和 `authUrl`；
2. 用系统默认浏览器打开 `authUrl`，轮询 `GET .../auth/token?state=...`；
3. 授权成功后拿到 access/refresh token，加密写入本机 vault，过期前自动刷新；
4. 对话请求发往 `POST {base}/v2/chat/completions`，按标准 OpenAI Chat 请求与
   SSE 流式响应处理，并带上官方桌面客户端的归属头和会话 ID。

默认使用国际站 `https://www.workbuddy.ai`（Origin/Referer 同源）；大陆账号用
`X-Whalegate-Realm: cn` 切换到 `https://copilot.tencent.com`（Origin/Referer
为 `https://www.codebuddy.cn`）。登录是用户在自己的浏览器里授权自己的账号，
本项目不附带任何 key，也不绕过登录或付费限制。

旧的 cookie + ACP（Agent Client Protocol）over SSE 路径仍保留：vault 里没有
OAuth token 时自动使用；账号只有 cookie 时也能继续工作。ACP 流程是创建会话后，
向 `<endpoint>/acp/bootstrap` POST JSON-RPC 批，再从 SSE 读取
`agent_message_chunk`、`agent_thought_chunk`、`usage_update`。

平台配置：

```yaml
base_url: https://www.workbuddy.ai
headers:
  X-Whalegate-Login: oauth      # oauth（默认）| browser
  X-Whalegate-Chat: direct      # direct（默认）| acp
  X-Whalegate-Realm: global     # global（默认）| cn
  X-Whalegate-Chat-Base: ""     # 可选，覆盖 OAuth/对话源站
  X-Whalegate-Model: ""         # 可选，固定默认模型；留空用上游的 auto
  X-Whalegate-Project-Id: ""    # 仅 ACP 兜底时用于团队空间归档
```

`models` 不要写死。WorkBuddy 的模型目录随账号和站点变化，适配器会在登录成功
后、以及每次服务启动时从
`/console/enterprises/{enterpriseId|personal}/models` 读取真实清单；控制台的
「刷新模型」也会重新拉取。`GET /p/workbuddy/v1/models` 在 `models` 留空时直接
返回上游当前可用模型。

这些 `X-Whalegate-*` 键是本地配置，不会发送给上游。`base_url` 为空时按 Realm
选择官网源站（global → `www.workbuddy.ai`，cn → `www.workbuddy.cn`）。适配器在
`internal/upstream/workbuddy`，刷新令牌时会轮换 refresh token，所以刷新用互斥锁
串行化；上游返回 12153 表示登录链失效，控制台会提示重新授权。切换 Realm 后旧
站点的 token 不会继续使用，控制台会重新要求授权。

限制：直连模式按标准 Chat Completions 转发 tools，上游返回的
`reasoning_content` 会转成推理增量；是否接受 tools 取决于账号和模型。ACP 模式
由 WorkBuddy 自己运行工具，不转发客户端 tools，多轮上下文会被压成一条 prompt。
OAuth/直连路径已在真实账号上跑通；协议是按公开客户端行为实现并用 mock 服务
覆盖，平台改版仍可能让协议失效。

> 一条 refresh token 链只能由一个进程使用。如果同时运行本网关和另一套独立的
> WorkBuddy 反代（例如 `tmpwb`），它们必须用各自的账号登录；共享同一条链会互相
> 把对方踢下线。本网关不会复制、导出或轮换已登录账号的 OAuth 令牌链。

## 聚合路由 auto

在 `config.yaml` 里打开 `auto.enabled: true` 并配置 `auto.keys` 后，网关多出
`http://127.0.0.1:8787/auto/v1`：

- 请求里写模型名，auto 从声明了该模型（或 `models` 留空透传）的平台里挑选；
  `model` 写 `"auto"` 或留空时取第一个可用平台的第一个模型；
- 优先健康平台，`strategy` 支持 `failover` 和 `round_robin`；
- 流式请求在第一个 SSE 事件前失败会自动换平台；已经输出后再出错只能以 SSE
  错误事件结束；
- auto 有自己的本地 key：平台 key 打不开 `/auto/v1`，auto 令牌也打不开单平台
  路由（全局令牌两者都可用）。

### 模型别名与能力

```yaml
model_map:                 # 全局：客户端模型名 → 上游模型名
  gpt-4o: moonshotai/kimi-k3.1-pro
  claude-sonnet: anthropic/claude-sonnet-4   # 平台名/模型：auto 固定到该平台
platforms:
  - name: nvidia
    model_map:             # 平台自己的表优先于全局表
      kim: moonshotai/kimi-k3.1-pro
    model_capabilities:    # 可选；声明后 auto 会跳过不支持该请求的平台
      moonshotai/kimi-k3.1-pro: { vision: false, tools: true, reasoning: true }
auto:
  enabled: true
  strategy: failover
  weighted: true           # 未设置时：failover 打开、round_robin 关闭
```

别名可以链式（最多 8 跳），成环时保持原名不动。`model_capabilities` 是建议性的：
只有当某个平台明确声明「不支持」时才会被跳过，未知模型永远不被过滤。

`weighted` 打开后，auto 按实测质量排序：首字节耗时（EWMA）、错误率、冷却状态和
账号可用性；24 小时没有样本的路由重新从零计分。

## 配置

- `config.example.yaml`：干净模板，适合入门。
- `config.yaml`：你自己的本地配置，不要提交到公开仓库（`.gitignore` 已排除）。

同一个 `config.yaml` 同时只运行一个网关实例：锁文件 `whalegate.lock` 由系统文件锁
持有，进程退出或崩溃即自动释放。重复双击 exe 会直接打开已在运行的那个控制台，
不会悄悄抢一个备用端口、也不会让两个进程争用同一份 vault 和登录令牌。

上游真 key 走环境变量，配置文件不落明文：

```yaml
platforms:
  - name: nvidia
    type: openai_responses
    base_url: https://integrate.api.nvidia.com/v1
    profile: chrome_133
    timeout: 300s
    keys: [sk-local-nvidia]
    accounts:
      - label: main
        api_key: ${NVIDIA_API_KEY}
    models:
      - moonshotai/kimi-k3.1-pro
```

没配环境变量的平台会被标记成 disabled，但仍在列表中可见。

### 平台级保护

```yaml
platforms:
  - name: kilo
    max_concurrent_streams: 2
    max_concurrent_requests: 8
    rpm: 40
    first_byte_timeout: 60s
```

- 名额满或触发 rpm 时返回 `429 + Retry-After`，不排队；auto 会换平台。
- 首字节超时默认 60s，超时后取消上游连接并视为可重试错误。
- 健康冷却优先遵从上游 `Retry-After`，冷却中的平台在 auto 排序里靠后。
- 用量按天累计到 `<session_dir>/usage.json`，保留 120 天。
- `proxy`（顶层）或平台级 `proxy`：`http://127.0.0.1:7890`、`socks5://…`，
  平台自己的优先；走代理时 TLS 指纹不变。
- `accounts[].daily_quota`：该账号每天最多服务多少次请求（0 = 不限）。用完后
  账号轮转跳过它，换下一个账号；所有账号都满时仍会尝试，不会让平台提前下线。

### 本地 key 的额度与生命周期

控制台签发的每个 key 可以单独设置：`rpm`、`tpm`、`daily_requests`、
`daily_tokens`（0 = 不限）、有效期天数、停用/启用。超限返回 `429 +
Retry-After`，config.yaml 里的 key 永远不限。计数在内存里，重启后从零开始。
`POST /api/tokens/revoke-all`（控制台令牌页「全部停用」）一键停用所有控制台 key。

## 控制台

打开网关地址就是控制台（窗口模式自带 WebView2，headless 时用浏览器）：

| 页面 | 内容 |
| --- | --- |
| 开始使用 | 平台状态、客户端配置生成、真实请求测试 |
| 平台与账号 | 接入地址、凭据来源、账号池、本地 key、模型、限制、健康状态、网页登录 |
| 运行监控 | 最近请求（可含重启前的持久化历史）、持久化用量、服务日志 |
| 设置与令牌 | 本地 key 签发/复制/停用/额度/有效期、模型别名表、运行信息、全局并发、聚合路由状态 |

三条约定：

- **凭证边界**：上游 key 只留在网关里，客户端只拿本地 key。
- **本地 key 可选**：平台没有配置 key、也没有签发过令牌时，本机程序可以匿名
  使用；一旦存在该平台的令牌或全局令牌，就必须出示。
- 页面每 4 秒轮询 `/api/state`，只重绘签名变化的区域；新签发的令牌明文只在
  创建响应里出现一次。

账号统计：平台卡片会显示本进程内每个账号的请求数、失败数、输入/输出 token、
今日配额用量和最近一次错误，方便判断是哪把 key 在出问题。

运维接口（都只在 loopback 上）：

| 接口 | 用途 |
| --- | --- |
| `GET /api/metrics` | Prometheus 文本格式：服务状态、各平台最近请求数、并发流、首字节 EWMA、错误率、今日 token |
| `GET /api/diag` | 诊断包 JSON：版本、平台配置（密钥、URL 参数已打码）、健康状态、最近日志 |
| `GET /api/logs/download` | 下载运行日志（密钥已打码） |
| `GET /api/requests?source=persisted` | 读取 `<session_dir>/requests.jsonl` 里重启前的请求记录 |

请求日志持久化在 `<session_dir>/requests.jsonl`（每行一条 JSON，0600），超过
8 MiB 时自动裁剪到最近 2 万条。

安全边界：

- 控制台只接受 loopback Host 和 loopback 对端地址，即使 `listen` 改成
  `0.0.0.0` 给手机用，控制台仍只在本机可达。
- 写操作要求 `X-Whalegate: 1` 头，防止跨站触发。
- 控制台不使用平台 key 认证。
- 会话目录里 `tokens.json` 是按设计保存明文的本地令牌（权限 0600）；上游 key
  和 cookie 则加密存放。

## 实现细节

- **IR**：`internal/ir` 按 Responses items 建模，而不是 chat messages。Responses
  是 chat 的超集，带 reasoning、加密推理块和 custom tool call；chat 形状会丢掉
  这些信息，所以 chat 和 Anthropic 都只是薄适配器。
- **TLS 指纹**：`bogdanfinn/tls-client`，默认 `chrome_133`。
- **账号池**：一个平台可挂多个上游 key；`round_robin` / `failover`，`weight`
  控制轮询比例。
- **并发**：全局流式与非流式分开计数，另有 `max_body_bytes`（默认 32 MiB）和
  每平台上限。
- **内存**：默认设置 `GOMEMLIMIT=220MiB`，长期挂机不涨。
- **端口占用**：窗口模式自动换端口；服务模式按配置报错。
- **自动排序**：auto 按每条路由的首字节 EWMA 和错误率打分（`weighted`），
  错误率过半的路由退到队尾半开试探，冷却中的路由只作为最后手段。

## 开发

```bash
go build ./...
go vet ./...
go test ./...
gofmt -l ./cmd ./internal
```

`make check` 等价于 build + vet + test。`make release` 生成带版本号的发行二进制
到 `../../whalegate-release/`（可用 `RELEASE_DIR` 覆盖）。

CI 在仓库根的 `.github/workflows/ci.yml`：Linux 和 Windows 各跑一遍
build/vet/test，Linux 额外跑 `-race`。源码里没有平台专属的 `syscall` 泄漏到
跨平台文件，`GOOS=linux go build ./...` 可用。

## 目录

```
tool/whalegate/
├── cmd/gateway/         入口：flag 解析、窗口/控制台两种启动、失败兜底
├── internal/
│   ├── config/          YAML 读取与校验
│   ├── ir/              协议中立的内核表示
│   ├── protocol/        Responses / Chat / Anthropic 编解码
│   ├── gateway/         路由、鉴权、限流、auto、控制台 API、用量统计
│   ├── upstream/        API 适配器、账号池、HTTP doer
│   │   ├── web/         recipe 驱动的网页会话
│   │   └── workbuddy/   WorkBuddy OAuth 直连 + ACP over SSE 适配器
│   ├── session/         DPAPI 加密的 cookie / key 保险箱
│   ├── launcher/        拉起浏览器、CDP 抓登录态
│   ├── desktop/         WebView2 原生窗口
│   ├── webui/           内嵌控制台页面
│   └── logbuf/          环形日志缓冲
├── scripts/env.sh       可选的 shell 环境辅助
├── config.example.yaml  配置模板
└── Makefile             可选快捷命令
```

## 已知状态与限制

- `go build ./...`、`go vet ./...`、`go test ./...` 通过。
- Windows 是主要目标：WebView2 窗口和 DPAPI 加密只在 Windows 可用；其它平台
  以 headless 模式运行，登录态使用不安全的明文 fallback。
- `doubao_web` 的 recipe 尚未在活站验证，接入前请先核对。
- WorkBuddy 的 OAuth 直连与 ACP 兜底均已实现并用 mock 服务覆盖，但真实账号可能
  因账号类型、项目权限或平台改版而不同；协议参考了 `ithtelab/workbuddy-manager`
  的公开实现（MIT），未复用其服务端代码。
- 本项目的网页会话能力依赖各平台前端，平台改版会导致失效；这类问题通常通过
  更新 recipe 或适配器解决。
