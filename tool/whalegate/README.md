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
| `.dev-sessions/` | 开发实例的会话目录（DPAPI 加密的上游凭据 + `tokens.json`），**不能入库** |
| `whalegate-release/` | 发行版：`whalegate.exe`（v0.1.2，15 MB）+ 精简配置 |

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
- **管理台 API**：`/api/state`、`/api/logs`、`/api/requests`、`/api/keys`、
  `/api/tokens`、`/api/login`、`/api/logout`、`/api/test`，只对 loopback Host
  应答，不用平台 key 认证

## 控制台

打开网关地址就是控制台（窗口模式自带 WebView2，`-headless` 时用
`http://127.0.0.1:8787/`）。八个页面，对应八件日常要做的事：

| 页面 | 干什么 |
| --- | --- |
| 总览 | 可用平台/模型数、网关卡地址、运行时长、会话存储方式；请求统计卡按最近 500 条请求在前端聚合（总请求、成功/失败、成功率、平均与 P95 耗时、tokens、最活跃平台与最常用模型 Top 3） |
| 平台 | 一行一个平台/渠道的表格：类型、状态、模型数、凭据来源、延迟。勾选后可批量测试、批量复制接入地址、批量删除本机 key；「测试全部可用平台」串行跑完每个平台 |
| 模型 | 按模型名聚合，一个模型一行，渠道以 chip 列出。单渠道直接「去试聊」，多渠道点 chip 带着该平台进试聊；整表可复制全部模型名 |
| 试聊 | 选平台+模型直接发一句话，走的是真实网关路径（`/p/<平台>/v1/chat/completions`），和外部客户端完全一样；回复里带耗时与 token 用量 |
| 接入 | 六步向导：上游清单 → 填 key → 取模型 → 本地 key → 客户端配置 → 验证 |
| 怎么用 | Base URL 与本地 key 的说明页，按平台给出可直接粘贴的客户端配置 |
| 令牌 | 本地 key 的签发、复制、删除。config.yaml 里的静态 key 标记为「来自 config.yaml」且不可删；新签发的明文只在当次显示，点「我已保存」即清空 |
| 日志 | 请求级日志（时间/平台/模型/状态/耗时/tokens/账户/说明，可筛选、复制、清空）+ 服务日志 |

两条贯穿全局的约定：

- **凭证边界只有一句**：上游 key 只留在网关里，客户端只拿本地 key。
- 页面每 1–4 秒轮询 `/api/state` 重绘，所以每个视图的数据都存在模块状态里、
  不留在 DOM，否则一刷新就丢；表格重绘前会比对新旧签名，签名没变就不重绘，
  以免抢走正在打字的焦点和滚动位置。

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
- `config.yaml` —— 实际在用的那份，挂了 11 个平台（kilo / pollinations /
  nvidia / nvidia-chat / ark / ark-responses / cf / openrouter / qianfan /
  modelscope / workbuddy，智谱那段被注释掉了）
- `whalegate-release/config.yaml` —— 发行版精简配置，4 个平台

网页会话（B 类）不用填 `base_url`，也不用填真 key：`type` 就是
`internal/upstream/web` 里的 recipe 名，在控制台点「登录」拉起真浏览器抓 cookie，
存进 DPAPI vault。加一套网页平台只需要加一个 recipe，不用改 config 的校验逻辑。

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
- 仓库是 git 了（从 `bf96b46 baseline` 起），日常每步改动单独一笔
- 发行版 `whalegate-release/whalegate.exe` 是 v0.1.2（12-15 重编），与当前源码
  同步；`make release` 现在输出到这个位置（原来输出到 `tool/whalegate-release/`，
  于是机器上同时存在两份 exe，看不出来谁新）
- **网页会话只到「能登录」，没到「能对话」**：
  - `doubao_web`：recipe 是按旧的页面结构写的，`/api/conversation/chat` 这类
    路径**没有在活站上验证过**，接之前先核对。
  - `workbuddy`：产品在 `www.workbuddy.cn/app`（`workbuddy.qq.com` 已 302 到营销
    页）。它的对话是 **ACP over SSE**——先 `POST /im/api/buddy/session/acp-credential`
    换凭据，再对 `<endpoint>/acp` 开流，要带 `Acp-Connection-Id` /
    `Authorization` / `Last-Event-ID`，回合用 `/acp/bootstrap` 引导，历史在
    `/api/session/messages`。recipe 的「单次 JSON POST 拿一段回复」表达不了这个
    协议，所以它的 recipe 标了 `unimplemented`：请求会立刻返回一句人话错误，而不是
    发一个必然 404 的请求。登录那一半是好的，抓到的 cookie 正是将来写 ACP 适配器
    要用的东西。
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
│   │                    同目录还有 reqlog.go（请求日志）、tokens.go（本地 key 存储）、
│   │                    webroute.go（控制台挂载与会话目录探测）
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
