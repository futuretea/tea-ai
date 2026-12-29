# `tea-ai`

轻量、高性能、零 CGO 单二进制 LLM API 网关，面向标准 API Key / Coding Plan / 中转站 / 本地模型，与 `@futuretea/tea` 原生集成。

## 核心特性

- **纯 Go 零 CGO 单二进制**：`CGO_ENABLED=0` 原生交叉编译 macOS / Linux / Windows 静态可执行文件，无外部运行时或原生插件依赖。
- **四协议原生直通 + 中心 Star-IR 互转**：原生支持 OpenAI Chat Completions (`/v1/chat/completions`)、OpenAI Responses (`POST /v1/responses` 与 `GET /v1/responses` 原生 WebSocket 透传，兼容 Codex CLI `zstd` 压缩与 `responses_websockets`)、Anthropic Messages (`/v1/messages`, `/v1/messages/count_tokens`) 与 Gemini (`/v1beta/models/...`)；同协议零开销字节级直通（保未知字段与 `cache_control`），跨协议经零依赖中心 Star-IR (`internal/protocol/ir`) 双向流式/非流式互转（含思考链规范化、`model(high)` 后缀、可逆 Tool ID 编码与历史对齐、Anthropic `cache_control` 规则与 `1h→5m` 自动降级重试、轻量 `payload` 规则）。
- **多 Key 池、开箱防封限流、上游 5h/24h 软上限与可选 uTLS 指纹**：Provider 支持多 Key 池化、按 Key 独立 TCP/TLS 连接池与 `proxy_url`、可选纯 Go `tls_fingerprint`（`chrome`/`firefox`/`safari`/`ios`/`edge`/`random`，支持 HTTP/2+gzip、HTTP/1.1、WebSocket 升级与 HTTP/SOCKS5 代理隧道）、按 Key `max_concurrency`/`max_rpm`/`min_interval_ms`（带随机微抖动防突刺）、同出口 `accounts_at_once` FIFO 排队限流，以及按 Key 可选 `max_5h_requests`/`max_rpd`/`max_day_tokens` 软上限（默认 0 关闭，跨重启从 SQLite `usage.db` 恢复计数，单号达限自动切兄弟号、全满回 429 + `X-Should-Retry: false` + 精确 `Retry-After`）；订阅型 Coding Plan 预设（`kimi-code`/`zhipu-coding`/`ark-coding`）开箱自带 `max_concurrency: 2`、`accounts_at_once: 1`、`min_interval_ms: 300`，且 `tea-ai provider add` 对本地聚合代理（CPA/magpie）自动启用 `passthrough_only: true`；路由组支持 `order` / `rotate` / `weight` / `usage` / `cheapest` / `fastest` / `drain` 七种策略、两段式不中断 `HoldWriter`（响应头默认 5 分钟超时可配，SSE 首帧暂扣超时仅刷出不中断健康慢思考连接）、`ExecutionSeq` 双层冷却与 `cooldowns.json` 跨重启持久化（对封禁/风控/WAF/认证账单与显式长窗限流禁止兜底穿透探测，全拦截时回传 `X-Should-Retry: false` + 精确 `Retry-After`；WS 错误帧与已提交 SSE 流内错误均闭环冷却，`/v1/models` 跳过硬隔离账号）以及 Prompt Cache 会话亲和。
- **声明式 YAML + 零明文密钥落盘**：默认 `~/.tea-ai/config.yaml`（或 `$TEA_AI_HOME/config.yaml`），`KeyRef` 强白名单仅允许 `vault:<id>`、`${ENV_VAR}` 或显式 `none`；默认使用 OS Keychain 存 256-bit 主密钥 + `0600` XChaCha20-Poly1305 密文库，无头环境支持显式 `encrypted-file`（Argon2id + XChaCha20-Poly1305），绝不静默回退明文；修改 `config.yaml` 自动无停机热重载并保注释写入。
- **零 CGO SQLite WAL 账本、版本迁移与多租户预算**：采用纯 Go `modernc.org/sqlite` WAL 异步批量落盘，热路径零阻塞；支持签发仅存 SHA-256 哈希的 `tea_sk_*` 客户端密钥，按日/周/月/总 Token & USD 上限与最大并发执行 Fail-Closed 原子预占扣费；内置 `PRAGMA user_version` 版本化 Schema 迁移（高版本 Fail-Closed）与默认 90 天老化清理（`server.usage_retention_days: 0` 可关闭，`>= 35` 天硬保护活跃窗口；删旧明细前同事务归档至 `client_keys`，保证客户端终身预算精确守恒）。
- **脱敏滚动诊断日志与远端共享安全**：默认仅监听本机 loopback；守护进程自动输出 `0600` 滚动 JSONL 日志（`$TEA_AI_HOME/daemon.log`，全值类型 Secret 脱敏、默认 `10 MiB × 3` 备份封顶，记录生命周期、热重载成败、IP Ban 与白名单遥测）并在响应头附带服务端生成 `X-Request-Id`，支持只读 `tea-ai daemon logs [--lines N] [--follow]`；远端共享需显式 `server.allow_remote: true`，支持 `management_secret`、Safe Mode、5 次失败/30 分钟 IP Ban、`/v1/tea-ai/{status,events,usage,me}`、带 `ETag`/`If-Match` CAS 的 `/_internal/config`、内嵌零外部 CDN 单页 Web UI (`/ui/`) 以及实时终端看板 `tea-ai top`。
- **与 `@futuretea/tea` 原生集成**：仓库内置零 npm 运行时依赖的扩展源码（[integrations/tea/](./integrations/tea/tea-ai-ext.ts)）、Agent 技能文档（[skills/tea-ai/SKILL.md](./skills/tea-ai/SKILL.md)）及 5 平台 npm 分发包装（[npm/tea-ai/](./npm/tea-ai/README.md)）。

## 明确非目标

- 不内置第三方订阅 OAuth/CLI 逆向、不引入外部 JS/Bun 插件运行时、不改写第三方 Agent 配置文件。

## 快速开始

### 1. 构建与初始化

```bash
# 从源码构建零 CGO 单二进制（需要 Go 1.26+）
CGO_ENABLED=0 go build -o tea-ai ./cmd/tea-ai
# 或直接通过 go install 安装到 GOBIN
CGO_ENABLED=0 go install github.com/futuretea/tea-ai/cmd/tea-ai@latest

# 初始化 ~/.tea-ai/config.yaml
./tea-ai init

# 通过 stdin 安全录入 Provider API Key（写入加密 Vault，绝不经过 argv 或明文落盘）
printf '%s\n' "$DEEPSEEK_API_KEY" | ./tea-ai provider add deepseek --api-key-stdin

# 测试连通性并启动后台守护进程
./tea-ai provider test deepseek
./tea-ai daemon start
./tea-ai doctor
```

### 2. 配置示例（`~/.tea-ai/config.yaml`）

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
  # 远端共享时启用（严禁明文；须 >= 16 字符、非纯空白且不得以 tea_sk_ 开头）：
  # 注意：在 `tea-ai daemon start` 托管下切勿引用 `${TEA_AI_MANAGEMENT_SECRET}`
  # （该变量是 @futuretea/tea 客户端环境变量，后台派生守护进程时会被自动剥离）；
  # 请使用独立服务端环境变量（如 `${TEA_AI_SERVER_MANAGEMENT_SECRET}`）或 `vault:<id>`。
  # management_secret: ${TEA_AI_SERVER_MANAGEMENT_SECRET}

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
    strategy: rotate
    members:
      - deepseek/deepseek-chat#default
      - deepseek/deepseek-chat#backup
    affinity:
      mode: auto
      rebind_on: quota

routing:
  cooldown_base_seconds: 30
  transient_cooldown_seconds: 5
```

## 常用 CLI 命令

所有查询与管理命令均支持 `--json` 输出纯结构化 JSON（失败时 stdout 为空、stderr 输出 JSON 错误信封）。

```bash
# Provider 与多 Key 管理（Coding Plan 预设自动应用开箱防封限流；本地聚合代理自动启用 --passthrough-only；支持可选 5h/24h 软上限与 uTLS 指纹）
tea-ai provider add <id> [--preset P] [--chat-url URL] [--passthrough-only] [--proxy-url URL] [--tls-fingerprint chrome] [--max-concurrency N] [--max-rpm N] [--accounts-at-once N] [--min-interval-ms MS] [--max-5h-requests N] [--max-rpd N] [--max-day-tokens N] --api-key-stdin
tea-ai provider list
tea-ai provider test <id>
tea-ai provider key add <provider> <key-id> --api-key-stdin [--weight N] [--priority N] [--proxy-url URL] [--tls-fingerprint chrome] [--max-concurrency N] [--max-rpm N] [--min-interval-ms MS] [--max-5h-requests N] [--max-rpd N] [--max-day-tokens N]

# 路由组与冷却
tea-ai group add <id> --strategy rotate --member <provider>/<model>[#<key>]
tea-ai group list
tea-ai cooldown reset [--provider P]

# 客户端密钥与用量账本（注：usage --range all 仅查询保留期内明细；客户端终身预算由归档列永久守恒）
tea-ai key create <name> --role user --allow-model "group/*" --alias "fast=group/coding" --day-tokens 200000 --day-usd 5.0
tea-ai key list
tea-ai key limit <id> --day-usd 10.0
tea-ai key revoke <id>
tea-ai usage --range 24h
tea-ai usage prune [--older-than 90d] [--dry-run]

# 守护进程与实时观测
tea-ai daemon start | status | reload | restart | stop | logs [--lines 50] [--follow]
tea-ai top [--once] [--json]
tea-ai models [refresh]
tea-ai doctor
```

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

- **本机 `/ui/` 登录**：在 Web UI 选择 `Local / Management` 模式，凭据取自 `0600` 权限的 `~/.tea-ai/daemon.json`（或 `$TEA_AI_HOME/daemon.json`）中的 `token` 字段；该 token 仅接受专用本机 loopback 控制通道。
- **远端 `management_secret`**：须 `>= 16` 字符、非纯空白且严禁以 `tea_sk_` 开头；仅限 `/_internal/*` 控制面，**绝不可**用于 `/v1/*` 推理或 `/v1/tea-ai/*`；日常只读监控与看板应优先签发可随时吊销的 `readonly` `tea_sk_*` 密钥，避免共享静态高权密钥。
- **客户端密钥 `tea_sk_*`**：`--role admin` 仅授予全局只读观测 + 推理能力，**绝不赋予** `/_internal/*` 管理或配置写权限；`--role readonly` 仅授予全局只读观测；`--role user` 仅授予受限推理与自身用量/身份。

## 远端共享安全清单

1. 显式配置 `server.allow_remote: true`：若直连监听非 loopback 地址（如 `0.0.0.0:3435`），未开启时启动直接以安全退出码 `4` 拒绝；若置于同机 Nginx/Caddy TLS 反代后监听 `127.0.0.1:3435`，同样应配置 `server.allow_remote: true` 与 `server.trusted_proxies: ["127.0.0.1/32", "::1/128"]`，此时 `tea-ai` 会自动分离独立本机控制端口、在主监听端口禁用 `daemon.json` token，并按反代真实客户端 IP 执行 IP Ban（不误锁本机 CLI）。
2. 通过 `${TEA_AI_SERVER_MANAGEMENT_SECRET}`（独立服务端环境变量，切勿在 `tea-ai daemon start` 托管的 `config.yaml` 中引用客户端变量 `${TEA_AI_MANAGEMENT_SECRET}`）或 `vault:<id>` 配置 `server.management_secret`（须 `>= 16` 字符、非纯空白且不得以 `tea_sk_` 开头）；远端模式下未配置管理密钥时自动强制进入 `safe_mode`（允许控制面只读观测，禁止远端管理写操作）。
3. 通过 `tea-ai key create` 为成员或客户端签发最小权限的 `tea_sk_*` 密钥（日常只读巡检优先 `--role readonly`；注意 `--role admin` 仅含全局观测与推理、无 `/_internal/*` 控制权限；本机 `daemon.json` bearer token 仅接受专用本机控制通道，绝不接受主远端监听来源）。
4. 对接同机聚合代理上游（自带账号池与限流退避）时，建议在对应 Provider 上启用 `passthrough_only: true`：严禁静默跨协议翻译与 Anthropic `1h→5m` 静默重放、默认关闭 `tea-ai` 侧冷却与 20s 提前断流，并透传原始 `Retry-After` 与 `X-Should-Retry: false` 防止客户端重试放大。
5. 建议置于 TLS 反向代理之后使用（`tea-ai` 对所有 SSE 流自动输出 `X-Accel-Buffering: no`，并在转发上游前剥离 `X-Forwarded-*`、`Cookie`、`Origin` 等边界头）。

## 与 `@futuretea/tea` 集成

本仓库自包含零 npm 运行时依赖的 `@futuretea/tea` 扩展（位于 [integrations/tea/tea-ai-ext.ts](./integrations/tea/tea-ai-ext.ts)）与 5 平台 npm 分发脚本（[scripts/stage-npm-packages.mjs](./scripts/stage-npm-packages.mjs)）：

- 逐模型自动选择原生协议端点（`/v1/responses`、`/v1/messages`、`/v1/chat/completions`、`/v1beta/models`），精确十进制定价、`forceAdaptiveThinking` 与 `thinkingLevelMap`。
- `proper-lockfile` 兼容的原子 `models.json` 同步（保留兄弟 Provider，永不向 `models.json` 写入明文密钥或本机 token）。
- 感知 `tea/<id>` 虚拟路由的紧凑状态栏与 `/ai status|models|sync|reload|cooldown reset|usage|me|footer` 命令族：当远端使用普通 `user` 角色 `tea_sk_*` 密钥时，`/ai` 与 `/ai status` 在遇到 `403` 后会自动降级展示 `/v1/tea-ai/me`（自身角色、当日用量与在途数），且状态栏会按当前 `(root, token)` 缓存 403 状态避免重复探测。
- 本机模式按需自动拉起并平滑升级守护进程；远端模式通过 `/login tea-ai` 将 `tea_sk_*` 写入 `0600 auth.json`。
- 远端模式下执行 `/ai reload` 或 `/ai cooldown reset` 需要通过客户端环境变量 `TEA_AI_MANAGEMENT_SECRET` 提供控制面密钥（不会把客户端 `tea_sk_*` 发往 `/_internal/*`）。**安全提示**：请仅在临时执行远端运维时按需注入 `TEA_AI_MANAGEMENT_SECRET`，切勿将其长期 `export` 在日常编码 Agent 的 shell 环境中（且切勿在服务端 `config.yaml` 中引用 `${TEA_AI_MANAGEMENT_SECRET}`，该变量在 `tea-ai daemon start` 派生后台进程时会被自动剥离）。

在宿主中接入示例：

```ts
import { registerTeaAIExtension } from "@futuretea/tea-ai";

registerTeaAIExtension(pi);
```

本地打包 5 平台 npm 产物：

```bash
make npm-stage VERSION=0.1.0
```

## 开发与质量门禁

```bash
make ci
```

`make ci` 串联执行 `go vet`、`golangci-lint`（`bodyclose`/`exhaustive`/`staticcheck`/`errcheck`）、macOS/Linux/Windows 零 CGO 编译与测试编译、`go test -race -count=1 ./...`、Node.js 扩展与 5 平台 npm 打包测试、8 组 Fuzz 烟测、`tea-guard check --all` & `tea-guard test`（全部架构分层与安全原语门禁，零错误零警告）以及 `gitleaks` 密钥扫描。

详细架构边界与审查标准见 [CONTRACT.md](./CONTRACT.md) 与 [REVIEW.md](./REVIEW.md)；版本变更见 [CHANGELOG.md](./CHANGELOG.md)；安全漏洞报告方式见 [SECURITY.md](./SECURITY.md)。

## 开源协议

本项目基于 [MIT License](./LICENSE) 开源。
