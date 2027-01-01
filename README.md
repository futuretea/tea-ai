# `tea-ai`

轻量、高性能、零 CGO 单二进制 LLM API 网关：把 OpenAI / Anthropic / Gemini / DeepSeek / Coding Plan / 中转站 / 本地 Ollama 统一收口到一个本机或自托管 HTTP 端点，提供多 Key 池故障转移、四协议原生直通与互转、客户端密钥与 Token/USD 预算账本。

> **定位说明**：
> - **独立可用**：任何兼容 OpenAI / Anthropic / Gemini 的 SDK、CLI 或 IDE（如 Cursor、Claude Code、Codex CLI、OpenCode 等）均可直接接入，**无需安装 `@futuretea/tea`**（下文 [与 `@futuretea/tea` 集成](#与-futureteatea-集成可选) 仅为可选原生扩展，非通用 Node.js SDK）。
> - **完全本地、零外发遥测**：SQLite 用量账本、实时事件流与脱敏诊断日志均只保存在本机 `$TEA_AI_HOME`（默认 `~/.tea-ai/`），不向任何外部服务上报数据。
> - **明确非目标**：仅面向标准 API Key 与兼容端点；不内置第三方订阅 OAuth/CLI 逆向、不引入外部 JS/Bun 插件运行时、不改写第三方 Agent 配置文件。

---

## 5 分钟本地快速开始

### 1. 安装

```bash
# 方式 A：通过 npm 安装 5 平台预编译零 CGO 静态二进制（推荐，需 Node.js >= 22.18.0，支持 macOS / Linux / Windows）
npm install -g @futuretea/tea-ai

# 方式 B：通过 Go 安装（需 Go 1.26+，零 CGO）
CGO_ENABLED=0 go install github.com/futuretea/tea-ai/cmd/tea-ai@latest

# 方式 C：从源码构建
CGO_ENABLED=0 go build -o tea-ai ./cmd/tea-ai
```

### 2. 初始化并添加第一个 Provider

```bash
# 初始化 ~/.tea-ai/config.yaml（支持通过 TEA_AI_HOME 自定义数据目录）
tea-ai init

# 查看全部内置预设（openai / anthropic / gemini / deepseek / kimi-code / zhipu-coding / ark-coding / ollama 等）
tea-ai provider presets

# 方式 1（交互终端推荐）：隐藏输入 API Key 并存入加密 Vault（不经过 shell 历史与 argv）
tea-ai provider add deepseek

# 方式 2（脚本/非交互）：通过 stdin 管道写入加密 Vault
# macOS / Linux:
printf '%s\n' "$DEEPSEEK_API_KEY" | tea-ai provider add deepseek --api-key-stdin
# Windows PowerShell:
# $env:DEEPSEEK_API_KEY | tea-ai provider add deepseek --api-key-stdin

# 方式 3（引用环境变量）：传裸变量名（切勿加 $，也绝不传明文 Key；重启守护进程后生效）
tea-ai provider add deepseek --api-key-env DEEPSEEK_API_KEY

# 验证连通性并启动后台守护进程
tea-ai provider test deepseek
tea-ai daemon start
tea-ai doctor
```

> **安全提示**：使用 `--api-key-env` 时只传环境变量**名称**（如 `--api-key-env DEEPSEEK_API_KEY`），切勿写 `$DEEPSEEK_API_KEY`（shell 会在 `tea-ai` 执行前展开密钥并残留在命令历史与进程参数中）。所有子命令均支持 `-h` / `--help` 查看完整参数与示例。

### 3. 签发客户端 Key 并发起第一条请求

所有 `/v1/*` 请求都要求认证（本机模式下可为应用签发 `tea_sk_*` 客户端密钥；本机管理 CLI 与 `@futuretea/tea` 扩展使用 `0600` 权限的 `~/.tea-ai/daemon.json` 中的本机 token）：

```bash
# 签发客户端密钥（原始 tea_sk_* 仅显示一次，库中仅存 SHA-256 哈希）
tea-ai key create my-app
export TEA_KEY="tea_sk_..."   # 替换为上一步输出的原始密钥

# 列出可用模型（model 字段必须带 <provider>/ 或 group/ 前缀）
curl -s http://127.0.0.1:3435/v1/models \
  -H "Authorization: Bearer $TEA_KEY"

# 发起首条 OpenAI Chat Completions 请求
curl -s http://127.0.0.1:3435/v1/chat/completions \
  -H "Authorization: Bearer $TEA_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "deepseek/deepseek-chat",
    "messages": [{"role": "user", "content": "Say hello in 5 words."}]
  }'
```

### 4. SDK 与主流工具接入速查

网关同时接受 `Authorization: Bearer <tea_sk_...>` 与 `x-api-key: <tea_sk_...>`（Gemini 路径亦支持 `x-goog-api-key`），并且支持四协议原生直通与跨协议自动互转：

| 客户端 / SDK | Base URL | API Key | Model 写法 |
| --- | --- | --- | --- |
| OpenAI SDK / Cursor / 兼容客户端 | `http://127.0.0.1:3435/v1` | `tea_sk_...` | `deepseek/deepseek-chat` 或 `group/coding` |
| Anthropic SDK / Claude Code | `http://127.0.0.1:3435`（SDK 自动拼 `/v1/messages`） | `tea_sk_...`（`x-api-key` 或 `Bearer` 均可） | `anthropic/claude-sonnet-4-6` 或跨协议 `deepseek/deepseek-chat` |
| OpenAI Responses / Codex CLI | `http://127.0.0.1:3435/v1`（支持 HTTP 与 WS `/v1/responses`） | `tea_sk_...` | `openai/gpt-5` 或 `group/<id>` |
| Gemini 客户端 | `http://127.0.0.1:3435`（官方 SDK）或 `http://127.0.0.1:3435/v1beta`（按版本前缀拼接的客户端） | `tea_sk_...` | `<provider>/<model>`（原生 HTTP 路径为 `/v1beta/models/<provider>/<model>:generateContent` 或 `:streamGenerateContent`） |

> **收尾与排障**：首条请求若返回 `401`/`502`，运行 `tea-ai doctor` 与 `tea-ai daemon logs --lines 50` 查看诊断线索；测试结束可执行 `tea-ai daemon stop` 停止后台守护进程。

---

## 核心特性

- **纯 Go 零 CGO 单二进制**：`CGO_ENABLED=0` 原生交叉编译 macOS / Linux / Windows 静态可执行文件，无外部运行时或原生插件依赖。
- **四协议原生直通与跨协议互转**：支持 OpenAI Chat Completions (`/v1/chat/completions`)、OpenAI Responses (`POST /v1/responses` 与 `GET /v1/responses` 原生 WebSocket 透传，兼容 Codex CLI `zstd` 压缩与 `responses_websockets`)、Anthropic Messages (`/v1/messages`, `/v1/messages/count_tokens`) 与 Gemini (`/v1beta/models/...`)；同协议零开销字节直通（保未知字段与 `cache_control`），跨协议经零依赖星型中心 IR 双向流式/非流式互转（含思考链规范化、`model(high)` 后缀、可逆 Tool ID 编码与历史对齐、Anthropic `cache_control` 规则与 `1h→5m` 自动降级重试、轻量 `payload` 规则）。
- **多 Key 池、路由策略与连接隔离**：Provider 支持多 Key 池化、按 Key 独立 TCP/TLS 连接池与 `proxy_url`，以及可选纯 Go `tls_fingerprint`（`chrome`/`firefox`/`safari`/`ios`/`edge`/`random`，支持 HTTP/2+gzip、HTTP/1.1、WebSocket 升级与 HTTP/SOCKS5 代理隧道）；路由组支持 `order` / `rotate` / `weight` / `usage` / `cheapest` / `fastest` / `drain`（`drain` 为 `order` 别名）及 Prompt Cache 会话亲和。
- **开箱防封限流、上游 5h/24h 软上限与持久化冷却**：支持按 Key `max_concurrency`/`max_rpm`/`min_interval_ms`（带随机微抖动防突刺）、同出口 `accounts_at_once` FIFO 排队限流，以及按 Key 可选 `max_5h_requests`/`max_rpd`/`max_day_tokens` 软上限（默认 0 关闭，跨重启从 `usage.db` 恢复，单号达限自动切兄弟号、全满回 429 + `X-Should-Retry: false` + 精确 `Retry-After`）；订阅型 Coding Plan 预设（`kimi-code`/`zhipu-coding`/`ark-coding`）开箱自带 `max_concurrency: 2`、`accounts_at_once: 1`、`min_interval_ms: 300`，对本地聚合代理（如 CPA / Magpie）自动启用 `passthrough_only: true`；支持两段式不中断慢思考超时（响应头默认 5 分钟超时可配，SSE 首帧暂扣超时仅刷出不中断健康上游）、双层冷却与 `cooldowns.json` 跨重启持久化（封禁/风控/WAF/认证账单与显式长窗限流禁止穿透探测，WS 错误帧与已提交 SSE 流内错误均闭环冷却，`/v1/models` 跳过硬隔离账号）。
- **声明式 YAML 与零明文密钥落盘**：默认 `~/.tea-ai/config.yaml`（或 `$TEA_AI_HOME/config.yaml`），`KeyRef` 白名单仅允许 `vault:<id>`、`${ENV_VAR}` 或显式 `none`；默认用 OS Keychain 存 256-bit 主密钥 + `0600` XChaCha20-Poly1305 密文库，无头环境支持显式 `encrypted-file`（Argon2id + XChaCha20-Poly1305），绝不静默回退明文；修改 `config.yaml` 自动无停机热重载（`server.listen`、`server.allow_remote` 与进程环境变量变更需 `tea-ai daemon restart`）。
- **零 CGO SQLite WAL 账本与多租户预算**：采用纯 Go `modernc.org/sqlite` WAL 异步批量落盘，热路径零阻塞；支持签发仅存 SHA-256 哈希的 `tea_sk_*` 客户端密钥，按日/周/月/总 Token & USD 上限与最大并发执行 Fail-Closed 原子预占扣费；内置 `PRAGMA user_version` 版本化 Schema 迁移（高版本 Fail-Closed）与默认 90 天老化清理（`server.usage_retention_days: 0` 可关闭，`>= 35` 天硬保护活跃窗口；删旧明细前同事务归档至 `client_keys`，保证客户端终身预算精确守恒）。
- **脱敏滚动诊断日志、远端安全与实时观测**：默认仅监听 loopback；守护进程自动输出 `0600` 滚动 JSONL 日志（`$TEA_AI_HOME/daemon.log`，全值类型 Secret 脱敏、默认 `10 MiB × 3` 备份封顶，记录生命周期、热重载成败、401/403 拒绝、IP Ban 与白名单本地事件）并在响应头附带服务端生成 `X-Request-Id`，支持只读 `tea-ai daemon logs [--lines N] [--follow]`；远端共享需显式 `server.allow_remote: true`，内置 `management_secret`、Safe Mode、5 次失败/30 分钟 IP Ban、`/v1/tea-ai/{status,events,usage,me}`、带 `ETag`/`If-Match` CAS 的 `/_internal/config`、零外部 CDN 单页 Web UI (`/ui/`) 与实时终端看板 `tea-ai top`。

---

## 常用 CLI 命令与配置示例

所有命令与子命令均支持 `-h` / `--help` 查看全部选项；除前台常驻的 `serve` 与流式 `daemon logs --follow` 外，均支持 `--json` 输出纯结构化 JSON（失败时 stdout 为空、stderr 输出 JSON 错误信封；`top --json` 自动以单次快照 `--once` 输出）。

```bash
# 1. Provider、预设、自定义中转站与多 Key 管理
# 注意：--chat-url / --responses-url / --anthropic-url 均填 base URL（如 https://relay.example.com/v1），
# 切勿附带 /chat/completions、/responses 或 /messages 动作后缀（tea-ai 会自动拼接）。
# 若对非 loopback 上游使用 --no-auth，必须显式附带 --allow-unauthenticated-remote。
tea-ai provider presets
tea-ai provider add <id> [--preset P] [--chat-url BASE_URL] [--passthrough-only] [--proxy-url URL] [--tls-fingerprint chrome] [--max-concurrency N] [--max-rpm N] [--accounts-at-once N] [--min-interval-ms MS] [--max-5h-requests N] [--max-rpd N] [--max-day-tokens N] [--api-key-stdin|--api-key-env ENV_NAME|--no-auth]
# 示例：对接本机 Magpie（默认 127.0.0.1:3425，自动启用 passthrough_only: true）
tea-ai provider add magpie --chat-url http://127.0.0.1:3425/v1 --responses-url http://127.0.0.1:3425/v1 --anthropic-url http://127.0.0.1:3425 --gemini-url http://127.0.0.1:3425/v1beta --no-auth
tea-ai provider list
tea-ai provider test <id>
tea-ai provider key add <provider> <key_id> --api-key-stdin [--weight N] [--priority N] [--proxy-url URL] [--tls-fingerprint chrome] [--max-concurrency N] [--max-rpm N] [--min-interval-ms MS] [--max-5h-requests N] [--max-rpd N] [--max-day-tokens N]

# 2. 路由组与冷却
# 注：--weight 仅在 strategy=weight 下生效；drain 为 order 的兼容别名。
tea-ai group add <id> --strategy rotate --member <provider>/<model>[#<key>]
tea-ai group list
tea-ai group show <id>
tea-ai cooldown reset [--provider P] [--key K] [--model M]

# 3. 客户端密钥与用量账本
# 注：--role 默认 user；省略 --allow-model 表示允许全部模型；支持 --day/week/month/total-tokens 与 --day/week/month/total-usd；
# 未在内置目录或 providers.<provider>.models.<id>.pricing 中定价的模型，设置 USD 限额时按 $0.0001 下限预占并按 $0 结算。
# usage --range all 仅查询保留期内明细；客户端终身预算由归档列永久守恒。
tea-ai key create <name> [--role user|readonly|admin] [--allow-model "group/*"] [--alias "fast=group/coding"] [--max-concurrency N] [--day-tokens N] [--day-usd F]
tea-ai key list
tea-ai key limit <id> --day-usd 10.0
tea-ai key revoke <id>
tea-ai usage --range 24h [--key <key_id>]
tea-ai usage prune [--older-than 90d] [--dry-run]

# 4. 加密 Vault 管理（可用于存储 server.management_secret 等自定义 vault:<id> 密文）
tea-ai vault status
printf '%s\n' "$MGMT_SECRET" | tea-ai vault set server/management --stdin
tea-ai vault list
tea-ai vault remove server/management

# 5. 守护进程、目录与健康检查
tea-ai daemon start | status | reload | restart | stop | logs [--lines 50] [--follow]
tea-ai top [--once] [--json]
tea-ai models [refresh]
tea-ai doctor
```

**常见 CLI 退出码**：`0` 成功 · `1` 参数/配置/内部错误 · `2` 上游探活/请求错误 · `3` 守护进程通信错误 · `4` 安全/Vault/明文密钥拦截 · `5` 资源不存在 · `130` 中断信号。

**注释保留边界**：通过 CLI 修改 `config.yaml` 会尽量按 YAML AST 原位保留注释与键序；若原文件为空或无法按映射合并，则安全回退为标准 2 空格 YAML 序列化。

### 配置示例（`~/.tea-ai/config.yaml`）

```yaml
version: 1
server:
  listen: 127.0.0.1:3435
  allow_remote: false
  safe_mode: false
  # 诊断日志级别（debug | info | warn | error，默认 info，支持热重载动态调整）：
  log_level: info
  # usage_events 明细保留天数（省略默认 90 天；0 禁用自动清理；最小 35 天；清理前同事务归档客户端终身预算）：
  usage_retention_days: 90
  # 远端管理密钥（严禁明文；强度规则与环境变量命名约定见下文「双平面凭据与权限矩阵」）：
  # management_secret: vault:server/management

providers:
  deepseek:
    preset: deepseek
    keys:
      - id: default
        api_key: vault:deepseek/default
        weight: 2
      - id: backup
        api_key: ${DEEPSEEK_BACKUP_KEY}
        weight: 1
  anthropic:
    preset: anthropic
    api_key: vault:anthropic/default

groups:
  coding:
    strategy: weight
    members:
      - deepseek/deepseek-chat#default
      - deepseek/deepseek-chat#backup
    affinity:
      mode: auto
      rebind_on: quota

routing:
  # 可选覆盖（默认 cooldown_base_seconds: 15，transient_cooldown_seconds: 5）：
  cooldown_base_seconds: 30
  transient_cooldown_seconds: 5
```

---

## 无头 Linux / `systemd` 与 Vault 配置

默认情况下 `tea-ai` 使用系统钥匙串（macOS Keychain / Linux Secret Service / Windows Credential Manager）存放 256-bit 主密钥并加密 `~/.tea-ai/keychain-vault.enc`。在无桌面会话的 Linux 服务器、容器或 CI 中，请显式切换到 `encrypted-file` 模式（Argon2id + XChaCha20-Poly1305，`~/.tea-ai/credentials.enc`，绝不静默回退明文）：

```bash
# 1. 创建私有目录与 0600 随机口令文件（必须仅属主可读写，否则 Fail-Closed 退出码 4；切勿把明文口令放进命令行参数）
install -d -m 700 /etc/tea-ai
install -m 600 /dev/null /etc/tea-ai/vault.pass
openssl rand -base64 32 > /etc/tea-ai/vault.pass
# 若 systemd 以非 root 专用用户运行，请将 /etc/tea-ai 与 vault.pass 属主改为该用户（chown <user>:<group>）。

# 2. 指定 encrypted-file 后端并写入密文（或放进 systemd EnvironmentFile）
export TEA_AI_CREDENTIAL_STORE=encrypted-file
export TEA_AI_VAULT_PASSPHRASE_FILE=/etc/tea-ai/vault.pass

tea-ai vault status
printf '%s\n' "$DEEPSEEK_API_KEY" | tea-ai provider add deepseek --api-key-stdin
printf '%s\n' "$MGMT_SECRET" | tea-ai vault set server/management --stdin
tea-ai doctor
```

- 在 `systemd` 服务中推荐前台运行 `ExecStart=/usr/local/bin/tea-ai serve`，配合 `EnvironmentFile=/etc/tea-ai/env`（内含 `TEA_AI_HOME`、`TEA_AI_CREDENTIAL_STORE=encrypted-file`、`TEA_AI_VAULT_PASSPHRASE_FILE` 及所需的上游 `${ENV_VAR}`）。
- 若使用 `tea-ai daemon start` 后台启动，CLI 会读取口令经匿名管道一次性传递给守护进程并剥离敏感环境变量；修改环境变量、`server.listen` 或 `server.allow_remote` 后须执行 `tea-ai daemon restart`。
- `keychain-vault.enc` 与 `credentials.enc` 不能在同一 `$TEA_AI_HOME` 中混用，检测到双库冲突会 Fail-Closed（退出码 `4`）。

---

## HTTP 端点与内置 Web UI

| 路径 | 说明 |
| --- | --- |
| `GET /v1/models` | 聚合已启用 Provider 与路由组的模型列表（含 `native_endpoints`、定价与推理能力） |
| `POST /v1/chat/completions` | OpenAI Chat Completions（同协议原生直通，跨协议 Star-IR 互转） |
| `POST /v1/responses`, `GET /v1/responses` (WS) | OpenAI Responses（HTTP + 原生 WebSocket 透传，兼容 `zstd` 入站压缩） |
| `POST /v1/messages`, `/v1/messages/count_tokens` | Anthropic Messages 与 Token 计数 |
| `POST /v1beta/models/{provider}/{model}:{action}` | Gemini `generateContent` / `streamGenerateContent` / `countTokens` |
| `GET /v1/tea-ai/status` | 运行态快照（版本、模式、冷却、在途请求、24h 用量） |
| `GET /v1/tea-ai/events` | 仅白名单元数据的实时 SSE 事件流（支持 `Last-Event-ID` 断点续传） |
| `GET /v1/tea-ai/usage` | 分页用量查询与按模型汇总（普通 `user` 密钥自动隔离为自身数据） |
| `GET /v1/tea-ai/me` | 当前调用方身份、角色与多窗口预算消耗 |
| `GET /_internal/health` | 控制面零 SQLite 健康与能力探测（返回 `safe_mode` 与 `can_mutate`：本机控制通道恒为 `true`，远端 `management_secret` 为 `!safe_mode`） |
| `GET /_internal/{status,usage,events}` | 控制面只读观测（供本机 `daemon.json` token 与远端 `management_secret` 使用；受管理鉴权与 IP Ban 保护，且在 `safe_mode: true` 下放行只读） |
| `GET/PUT /_internal/config` | 强 `ETag`/`If-Match` CAS 读写 `config.yaml`（受管理鉴权、IP Ban 与 Safe Mode 保护） |
| `POST /_internal/reload` | 立即触发 `config.yaml` 热重载（受管理鉴权、IP Ban 与 Safe Mode 保护） |
| `POST /_internal/cooldown/reset` | 清除活跃上游冷却（可选 JSON 体按 `provider`/`key_id`/`model` 过滤；受管理鉴权、IP Ban 与 Safe Mode 保护） |
| `POST /_internal/shutdown` | 优雅排空在途请求并停止守护进程（受管理鉴权、IP Ban 与 Safe Mode 保护） |
| `GET /ui/` | 内嵌单页 Web UI（零外部 CDN、严格 CSP、Bearer token 仅驻留浏览器内存、显式模式选择与串行预检） |

### 双平面凭据与权限矩阵

`tea-ai` 严格隔离**控制面**（`/_internal/*`）与**网关数据/观测面**（`/v1/*`）：

| 凭据类型 | `/_internal/health` (`can_mutate`) & 只读观测 (`status`/`usage`/`events`/`config`) | `/_internal/*` 写操作 (`PUT config` / `reload` / `cooldown/reset` / `shutdown`) | `/v1/tea-ai/{status,events}` | `/v1/tea-ai/{usage,me}` | `/v1/*` 推理与 `/v1/models` |
| --- | --- | --- | --- | --- | --- |
| 本机 `daemon.json` token（仅 loopback 控制通道） | 允许（`can_mutate: true`） | 允许（无视 `safe_mode`） | 允许 | 允许（全局） | 允许 |
| 远端 `management_secret`（`>= 16` 字符且非 `tea_sk_`） | 允许（`can_mutate: !safe_mode`） | 仅 `safe_mode: false` 允许（`safe_mode: true` 返回 403） | 401 | 401 | 401 |
| `tea_sk_*`（`--role admin`） | 401（计入 IP Ban） | 401（计入 IP Ban） | 允许 | 允许（全局） | 允许 |
| `tea_sk_*`（`--role readonly`） | 401（计入 IP Ban） | 401（计入 IP Ban） | 允许 | 允许（全局） | `/v1/models` 允许；推理 403 |
| `tea_sk_*`（`--role user`） | 401（计入 IP Ban） | 401（计入 IP Ban） | 403 | 允许（仅自身） | 允许（受模型/限额约束） |
| 未认证 / 无效 / 已吊销密钥 | 401（计入 IP Ban） | 401（计入 IP Ban） | 401（不计入 IP Ban） | 401（不计入 IP Ban） | 401（不计入 IP Ban） |

- **`/ui/` 登录模式**：
  - `Local / Management`：本机访问使用 `0600` 权限 `~/.tea-ai/daemon.json`（或 `$TEA_AI_HOME/daemon.json`）中的 `token`（仅接受专用 loopback 控制通道；当启用 `server.allow_remote: true` 时，主监听端口会拒绝该 token，请改访问 `daemon.json` 中 `addr` 记录的伴随 loopback 地址如 `http://127.0.0.1:<随机端口>/ui/`）；远端管理使用 `server.management_secret`。
  - `Client Key (tea_sk_)`：使用客户端密钥登录，按角色展示全局观测（`admin` / `readonly`）或自身用量/配额（`user`），不触发 `/_internal/*` 管理鉴权与 IP Ban。
- **远端 `management_secret` 规范**：须 `>= 16` 字符、非纯空白且严禁以 `tea_sk_` 开头；仅限 `/_internal/*` 控制面，**绝不可**用于 `/v1/*` 推理或 `/v1/tea-ai/*`；配置时请使用 `vault:<id>`（如 `vault:server/management`）或独立服务端环境变量（如 `${TEA_AI_SERVER_MANAGEMENT_SECRET}`），**切勿**在 `tea-ai daemon start` 托管的 `config.yaml` 中引用客户端变量 `${TEA_AI_MANAGEMENT_SECRET}`（派生后台进程时会自动剥离该变量）。日常只读监控与看板应优先签发可随时吊销的 `readonly` `tea_sk_*` 密钥，避免共享静态高权密钥。
- **客户端密钥 `tea_sk_*`**：`--role admin` 仅授予全局只读观测 + 推理能力，**绝不赋予** `/_internal/*` 管理或配置写权限；`--role readonly` 仅授予全局只读观测；`--role user` 仅授予受限推理与自身用量/身份。

---

## 远端共享安全清单

1. 显式配置 `server.allow_remote: true`：若直连监听非 loopback 地址（如 `0.0.0.0:3435`），未开启时启动直接以安全退出码 `4` 拒绝；若置于同机 Nginx/Caddy TLS 反代后监听 `127.0.0.1:3435`，同样应配置 `server.allow_remote: true` 与 `server.trusted_proxies: ["127.0.0.1/32", "::1/128"]`，此时 `tea-ai` 会自动分离独立本机控制端口（写入 `daemon.json`）、在主监听端口禁用 `daemon.json` token，并按反代真实客户端 IP 执行 IP Ban（不误锁本机 CLI）。
2. 按 [双平面凭据与权限矩阵](#双平面凭据与权限矩阵) 规范配置 `server.management_secret`（如 `vault:server/management` 或 `${TEA_AI_SERVER_MANAGEMENT_SECRET}`）：
   - **未配置时**：远端监听端口上的所有 `/_internal/*` 请求一律返回 `401`（绝不开放匿名只读），并强制进入 `safe_mode`；
   - **已配置且 `safe_mode: true` 时**：远端仅允许控制面只读观测，禁止配置写入与控制操作；本机 `daemon.json` 控制通道始终保留完整管理权限。
3. 通过 `tea-ai key create` 为成员或客户端签发最小权限的 `tea_sk_*` 密钥（日常只读巡检优先 `--role readonly`；注意 `--role admin` 仅含全局观测与推理、无 `/_internal/*` 控制权限）。
4. 对接同机聚合代理上游（自带账号池与限流退避）时，建议在对应 Provider 上启用 `passthrough_only: true`：严禁静默跨协议翻译与 Anthropic `1h→5m` 静默重放、默认关闭 `tea-ai` 侧冷却与 20s 提前刷出（普通上游到达 `bootstrap_timeout` 时 `HoldWriter` 也仅提交响应头并刷出已缓冲帧，不中断健康慢思考连接），并透传原始 `Retry-After` 与 `X-Should-Retry: false` 防止客户端重试放大。
5. 建议置于 TLS 反向代理之后使用（`tea-ai` 对所有 SSE 流自动输出 `X-Accel-Buffering: no`，并在转发上游前剥离 `X-Forwarded-*`、`Cookie`、`Origin` 等边界头）。

---

## 与 `@futuretea/tea` 集成（可选）

仅当你使用 `@futuretea/tea` 编码 Agent 时才需要本节；普通 HTTP / SDK / IDE 用户无需安装或配置 `@futuretea/tea`。

本仓库自包含零 npm 运行时依赖的 `@futuretea/tea` 扩展（位于 [integrations/tea/tea-ai-ext.ts](./integrations/tea/tea-ai-ext.ts)）与 5 平台 npm 分发脚本（[scripts/stage-npm-packages.mjs](./scripts/stage-npm-packages.mjs)）：

- 逐模型自动选择原生协议端点（`/v1/responses`、`/v1/messages`、`/v1/chat/completions`、`/v1beta/models`），精确十进制定价、`forceAdaptiveThinking` 与 `thinkingLevelMap`。
- `proper-lockfile` 兼容的原子 `models.json` 同步（保留兄弟 Provider，永不向 `models.json` 写入明文密钥或本机 token）。
- 感知 `tea/<id>` 虚拟路由的紧凑状态栏与 `/ai status|models|sync|reload|cooldown reset|usage|me|footer` 命令族：当远端使用普通 `user` 角色 `tea_sk_*` 密钥时，`/ai` 与 `/ai status` 在遇到 `403` 后会自动降级展示 `/v1/tea-ai/me`（自身角色、当日用量与在途数），且状态栏会按当前 `(root, token)` 缓存 403 状态避免重复探测。
- 本机模式按需自动拉起并平滑升级守护进程；远端模式通过 `/login tea-ai` 将 `tea_sk_*` 写入 `0600 auth.json`。
- 远端模式下执行 `/ai reload` 或 `/ai cooldown reset` 需通过客户端环境变量 `TEA_AI_MANAGEMENT_SECRET` 临时提供控制面密钥（不会把 `tea_sk_*` 发往 `/_internal/*`）。**安全提示**：仅在临时运维时按需注入，切勿长期 `export` 在日常编码 Agent 环境中（服务端命名规范见 [双平面凭据与权限矩阵](#双平面凭据与权限矩阵)）。

在 `@futuretea/tea` 宿主中注册扩展：

```ts
import { registerTeaAIExtension } from "@futuretea/tea-ai";

registerTeaAIExtension(pi);
```

本地打包 5 平台 npm 产物（需 Go 1.26+ 与 Node.js >= 22.18.0）：

```bash
make npm-stage VERSION=0.1.0
```

---

## 开发与质量门禁

```bash
make ci
```

`make ci` 串联执行 `go vet`、`golangci-lint`（`bodyclose`/`exhaustive`/`staticcheck`/`errcheck`）、macOS/Linux/Windows 零 CGO 编译与测试编译、`go test -race -count=1 ./...`、Node.js 扩展与 5 平台 npm 打包测试、8 组 Fuzz 烟测、`tea-guard check --all` & `tea-guard test`（全部架构分层与安全原语门禁，零错误零警告）以及 `gitleaks` 密钥扫描。

详细架构边界与审查标准见 [CONTRACT.md](./CONTRACT.md) 与 [REVIEW.md](./REVIEW.md)；版本变更见 [CHANGELOG.md](./CHANGELOG.md)；安全漏洞报告方式见 [SECURITY.md](./SECURITY.md)。

## 开源协议

本项目基于 [MIT License](./LICENSE) 开源。
