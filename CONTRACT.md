# `tea-ai` 仓库架构与原语契约

本文件定义 `github.com/futuretea/tea-ai` 的规范性模块边界、唯一原语闸口与跨切面不变量。任何变更若修改模块分层边界、持久化格式或安全原语，**MUST** 在同一次改动内同步更新本文件。

> **当前状态**：Slice 1–6 全量已落地（`foundation`、`storage` 含零 CGO `internal/store` SQLite WAL 账本与 `config` ETag CAS、`protocol` 含 `protocol/ir` 四协议中心 Star-IR 互转、`gateway` 含多客户端 Key 预算与 5 个观测 API、`interface` 含 `cli`/`daemon`/`webui` 内嵌单页控制台与 `tea-ai top`、`cmd/tea-ai` 薄入口，以及零 npm 运行时依赖的 `integrations/tea/` 原生扩展、`skills/tea-ai/SKILL.md` 与 5 平台 `npm/tea-ai/` 包装均已就位，并由 [tea-guard.yaml](./tea-guard.yaml) 与 `.tea-guard/tests/` 静态门禁强制校验）。后续任何改动边界或新增原语须同次更新本文件。

## 模块边界与依赖方向

`tea-ai` 采用严格 5 层单向依赖架构（仅允许高向低导入：`interface` → `gateway` → `protocol` → `storage` → `foundation`），由 [tea-guard.yaml](./tea-guard.yaml) 与 `go list` 静态门禁强制校验。禁止任何向上导入或目录级循环依赖。

```mermaid
flowchart TD
    CMD["cmd/tea-ai<br/>薄 CLI 入口（无业务逻辑）"]
    IFACE["interface 层<br/>internal/cli · internal/daemon · internal/webui<br/>命令分发 · 本地单实例守护进程 · 内嵌 Web UI"]
    GW["gateway 层<br/>internal/gateway<br/>恒定时间鉴权 · Provider/模型解析 · /v1/models 聚合"]
    PROTO["protocol 层<br/>internal/protocol · internal/protocol/ir<br/>四协议原生直通 · 中心 Star-IR 互转 · HoldWriter · UsageSniffer"]
    STORE["storage 层<br/>internal/config · internal/vault · internal/catalog · internal/store<br/>YAML 配置 · 加密密钥库 · 模型目录 · 零 CGO SQLite WAL 账本"]
    FOUND["foundation 层<br/>internal/foundation · internal/paths · internal/redact<br/>错误与退出码 · 私有目录/ACL · 全局 Secret 脱敏"]

    CMD --> IFACE & GW & PROTO & STORE & FOUND
    IFACE --> GW & PROTO & STORE & FOUND
    GW --> PROTO & STORE & FOUND
    PROTO --> STORE & FOUND
    STORE --> FOUND
```

### 允许的包导入规则

- **`foundation` 层**（已落地：`internal/foundation`, `internal/paths`, `internal/redact`）：叶子包，**禁止**导入任何其他 `internal/**` 包。
- **`storage` 层**（已落地：`internal/config`, `internal/vault`, `internal/catalog`, `internal/store`）：仅允许导入 `foundation` 层与同层声明的无环包（如 `catalog` 读 `config` DTO），禁止导入 `protocol`、`gateway`、`interface` 或 `cmd`。
- **`protocol` 层**（已落地：`internal/protocol`, `internal/protocol/ir`）：仅允许导入 `foundation` 层（及后续需要时的 `storage` 层），其中 `internal/protocol/ir` 为纯标准库叶子子包（零内部及第三方导入）；负责 HTTP 协议原生直通、中心 Star-IR 四协议互转、字节级改写、入站凭据剥离与流式旁路嗅探，不持有守护进程生命周期或 CLI 状态。
- **`gateway` 层**（已落地：`internal/gateway`）：仅允许导入 `protocol`、`storage` 与 `foundation` 层；负责恒定时间入站鉴权、多级模型解析、无串 Key 路由与 `/v1/models` 聚合，禁止导入 `interface` 或 `cmd`。
- **`interface` 层**（已落地：`internal/cli`, `internal/daemon`, `internal/webui`）：允许导入 `gateway`、`protocol`、`storage`、`foundation`，**禁止**导入 `cmd/**`；HTTP 处理器不得绕过 `storage`/`gateway` 抽象直接操作底层存储或密钥文件；`internal/webui` 仅内嵌静态资源并附加严格安全响应头，不承载业务存储或密钥逻辑。
- **`cmd/tea-ai`**：仅做参数解析与顶层装配，不承载核心业务逻辑。

## 既有原语与唯一闸口

| 原语 | 唯一入口路径 | 守住的不变量 | 禁止绕过方式与门禁规则 |
| --- | --- | --- | --- |
| `private-dirs` | `internal/paths/paths.go` (`EnsurePrivateDir`, `RefuseSymlink`), `internal/paths/fs_unix.go`, `internal/paths/fs_windows.go` | 拒绝目标与新建子目录中的符号链接/reparse point，强制 Unix `0700` 与当前有效 UID 校验（注：Windows 当前执行 reparse-point 校验，owner DACL 加固留作后续增强）。 | 在 `internal/paths/**` 之外直接调用 `os.Mkdir` / `os.MkdirAll`（`tea-guard.yaml`: `primitives: private-dirs`）。 |
| `atomic-write` | `internal/paths/paths.go` (`AtomicWriteFile`), `internal/paths/fs_unix.go`, `internal/paths/fs_windows.go` | 拒绝 symlink 目标与父目录，同目录 `0600` 临时文件写入 + `Sync` + 权限加固 + 跨平台原子替换（Unix `os.Rename` / Windows `MoveFileEx`）。 | 在 `internal/paths/**` 之外直接调用 `os.WriteFile`（`tea-guard.yaml`: `primitives: atomic-write`）。 |
| `file-lock` | `internal/paths/lock_unix.go`, `internal/paths/lock_windows.go` (`AcquireFileLock`, `(*FileLock).Unlock`) | 跨平台排他内核锁（Unix `unix.Flock` / Windows `windows.LockFileEx`），拒绝 symlink，幂等释放并关闭句柄。 | 在 `internal/paths/**` 之外直接调用 `unix.Flock` 或 `windows.LockFileEx`（`tea-guard.yaml`: `primitives: file-lock`）。 |
| `subprocess-env-scrub` | `internal/paths/paths.go` (`SensitiveEnvVars`, `ScrubSensitiveEnv`) | 启动子进程前大小写不敏感剥离 `TEA_AI_VAULT_PASSPHRASE`、`TEA_AI_VAULT_PASSPHRASE_FILE`、`TEA_AI_API_KEY`。 | 直接继承 `os.Environ()` 启动后台子进程而不经 `ScrubSensitiveEnv` 过滤。 |
| `secret-redaction` | `internal/redact/redact.go` (`Text`, `Registry`, `SecretString`) | 脱敏 PEM 私钥、`Authorization`/`x-api-key`/`x-goog-api-key`、`?key=`、JSON 密钥字段、常见厂商 token 前缀及注册字面量（`>= 6` 字节）；`SecretString` 屏蔽 `fmt` 格式化输出。 | 将原始密钥直接写入 stderr、日志或错误文本而不经 `redact.Text` / `Registry`。 |
| `config-store` | `internal/config/config.go` (`LoadFile`, `SaveFile`, `ResolveKeyRef`, `ResolveProviderKey`), `internal/config/cas.go` (`ReadRawWithETag`, `SaveRawCAS`), `internal/config/validate.go` (`ParseKeyRef`), `internal/config/validate_routing.go`, `internal/config/yaml_preserve.go` | `KnownFields(true)` 严格校验 `config.yaml`（含 `keys[]` 三态覆盖、`passthrough_only`、`proxy_url` 禁内嵌凭据、`server.trusted_proxies` 禁 `/0` 通配、`groups` 含 `bootstrap_timeout_seconds: -1` 显式禁超时、`routing`）；`KeyRef` 白名单禁止任意明文密钥入盘；非 loopback `none` 需显式 `allow_unauthenticated_remote: true`；`SaveFile` 与 `SaveRawCAS` 在排他锁下原子写入 `0600`（`SaveRawCAS` 强校验 `If-Match` ETag 与落盘前预检）。 | 绕过 `LoadFile`/`SaveFile`/`SaveRawCAS` 直接持久化配置、写入明文 API Key 或带凭据的 `proxy_url`。 |
| `vault-access` | `internal/vault/vault.go` (`Open`, `ResolveMode`, `ResolvePassphrase`), `internal/vault/crypto.go`, `internal/vault/keychain_*.go` | 默认 OS Keychain 存单 256-bit 主密钥 + `0600` XChaCha20-Poly1305 `keychain-vault.enc`（macOS 经 `security -i` stdin + 5s 超时，Linux 经 `secret-tool`，Windows 经 `CredReadW`/`CredWriteW`）；显式 `encrypted-file` 使用 Argon2id + XChaCha20-Poly1305；主密钥丢失、钥匙串不可用或双密文库冲突均 Fail-Closed（退出码 `4`）。 | 在 `internal/vault/**` 外调用系统钥匙串或引入明文密钥回退存储（`tea-guard.yaml`: `primitives: vault-access`, `pattern: safety/no-plaintext-credential-store`）。 |
| `sqlite-open-gate` | `internal/store/sqlite.go` (`Open`, `RecordUsageAsync`, `Flush`, `Close`), `internal/store/keys.go`, `internal/store/queries.go` | 唯一零 CGO `modernc.org/sqlite` 打开闸口（反 symlink、`0700` 父目录、`0600` DB、WAL、`busy_timeout(5000)`、单写连接）；热路径通过有界通道异步批量事务落盘，停机全量 Flush；客户端 API Key 仅存 SHA-256 哈希绝不明文落盘。 | 在 `internal/store/**` 外直接 `sql.Open("sqlite...")` 或引入 CGO 驱动（`tea-guard.yaml`: `primitives: sqlite-open-gate`, `forbid_imports: no-cgo-sqlite-driver`）。 |
| `budget-and-observability` | `internal/gateway/auth_budget.go`, `internal/gateway/observability.go`, `internal/daemon/ipban.go` | 多窗口（日/周/月/总 Token 与 USD）及并发上限原子 Reserve-Settle 预算门禁（账本故障 Fail-Closed）；`/v1/tea-ai/events` 仅广播白名单元数据事件支持 `Last-Event-ID`；远端共享需显式 `server.allow_remote: true`，管理鉴权 5 次失败封禁 IP 30 分钟，无管理密钥或显式启用 Safe Mode 时禁止远端管理写操作。 | 绕过 `BudgetManager` 放行受限 Key、在 `/v1/tea-ai/events` 透传提示词正文或密钥、或未显式 opt-in 开放非 loopback 监听。 |
| `inbound-cred-strip` | `internal/protocol/passthrough.go` (`CopySanitizedRequestHeaders`, `Forward`), `internal/protocol/hold.go` (`ForwardAttempt`), `internal/protocol/hold_sse.go`, `internal/protocol/translate_forward.go`, `internal/protocol/payload.go`, `internal/protocol/rewrite.go` (`StripQueryAuth`) | 转发上游前无条件剥离客户端入站 `Authorization`、`x-api-key`、`x-goog-api-key`、hop-by-hop 头、反代/浏览器边界头（`X-Forwarded-*`、`X-Real-IP`、`Forwarded`、`CF-*`、`True-Client-IP`、`Cookie`、`Origin`、`Referer`）、`Accept-Encoding` 及 query `key=`，强制 `Accept-Encoding: identity`，入站无 `User-Agent` 时显式抑制 Go 默认 `Go-http-client/1.1`，并仅注入目标 Provider 解析凭据；全部 SSE 响应附加 `X-Accel-Buffering: no`；同协议走零开销原生直通，跨协议走 `internal/protocol/ir` 星型中心 IR 互转；`passthrough_only` 上游严禁静默跨协议翻译与 Anthropic `1h→5m` 静默重放，且不触发默认 20s 提前断流、不截短上游 `Retry-After` 并对 429/配额错附加 `X-Should-Retry: false`；多候选 `ForwardAttempt` 在首个实质输出或 `48 帧 / 1 MiB / bootstrap_timeout` 前向客户端写 0 字节。 | 绕过 `protocol.Forward`/`ForwardAttempt` 直接透传原始 `r.Header` 或 `r.URL.RawQuery` 至上游。 |
| `star-ir-translation` | `internal/protocol/ir/translate.go` (`TranslateRequest`, `TranslateResponse`, `NewStreamTranslator`), `internal/protocol/ir/thinking.go`, `internal/protocol/ir/toolid.go`, `internal/protocol/ir/cache_control.go` | OpenAI Chat ↔ OpenAI Responses ↔ Anthropic Messages ↔ Gemini 四协议经星型中心 IR 双向互转（`internal/protocol/ir` 为纯标准库叶子子包，零向上依赖）；无状态可逆 `tea_tid_v1_` Tool ID 编码与历史对齐修复；`thoughtSignature` 按发行方隔离；Anthropic `cache_control` 绝不挂载至 `thinking`/空文本块且总数 `<= 4`（支持 `1h→5m` HTTP 400 自动降级重试）。 | 在 `gateway` 中硬编码两两协议拼接转换绕过中心 Star-IR，或跨厂商透传未隔离的 `thoughtSignature`。 |
| `cooldown-affinity-router` | `internal/gateway/cooldown.go`, `internal/gateway/classify.go`, `internal/gateway/router.go`, `internal/gateway/affinity.go`, `internal/gateway/execute.go` | 双层（`key` + `key/model`）单调 `ExecutionSeq` 防 ABA 与同窗口并发 429 防雪崩；`proxy_url` 连接池全量禁止跨源重定向（`ErrUseLastResponse`）；`affinity.json` LRU 封顶 `8192→4096`、60s 防抖经 `paths.AtomicWriteFile` 写 `0600` 且停机前 flush。 | 在 `gateway` 中绕过 `ProxyPool` 构造允许重定向的 `http.Client`，或每请求同步写 `affinity.json`。 |
| `daemon-lifecycle` | `internal/daemon/daemon.go` (`Start`, `(*Server).Shutdown`), `internal/daemon/config_api.go`, `internal/daemon/watcher.go` (`StartConfigWatcher`), `internal/daemon/client.go` (`Probe`, `StopRunning`, `ReloadRunning`, `ResetCooldown`, `EnsureDetached`), `internal/daemon/meta.go` (`IsLoopbackListenAddr`), `internal/webui/webui.go` | 默认强制 loopback 监听（非 loopback 须显式 `server.allow_remote: true`）；任何 `allow_remote: true` 实例（含置于本机 Nginx/Caddy 反代后的 `127.0.0.1` 监听）均独立开设伴随 loopback 控制端口写入 `daemon.json`，主监听端口彻底禁用 `daemon.json` 本机 token、与控制端口隔离 IP Ban 桶并在无 `management_secret` 时自动启用 Safe Mode；运行期热重载拒绝变更 `server.allow_remote` 或 `server.listen`（须 `daemon restart` 生效以守住监听拓扑隔离）；仅当 TCP 对端命中显式 `server.trusted_proxies`（规范化拒绝 `/0`、IPv4-mapped `<= /96` 与 `%zone`）时才从 `X-Forwarded-For` 最右非可信跳提取客户端 IP；跨平台排他锁 `daemon.lock` 单实例；先 `net.Listen` 再原子写 `0600` `daemon.json`；只读 `Probe` 不抢锁；后台脱离经匿名 stdin `BootstrapFrame` 传递凭据并剥离敏感 env；无外部依赖 `os.SameFile`+SHA-256 热重载校验失败必保旧快照；`/_internal/*`（含 `GET/PUT /_internal/config` 强 ETag CAS）全部恒定时间鉴权并受 5 次失败/30 分钟 IP Ban 与 Safe Mode 保护；`/ui/` 仅提供零外部 CDN 的内嵌静态页与严格 CSP 头；不设切断长 SSE 的全局 `WriteTimeout`。 | 未经 `allow_remote: true` 绑定非 loopback 端口、在 `Probe` 中抢占 `daemon.lock`、未鉴权暴露 `/_internal/*`、放行无 `If-Match` 配置写操作、或热重载校验失败覆盖活跃快照。 |
| `tea-ext-hygiene` | `integrations/tea/tea-ai-ext.ts`, `integrations/tea/models-json.ts`, `integrations/tea/fs-atomic.ts`, `integrations/tea/daemon-client.ts`, `npm/tea-ai/index.mjs`, `npm/tea-ai/bin/tea-ai.mjs` | `@futuretea/tea` 原生扩展与 5 平台 CLI 垫片仅依赖 `node:*` 内置模块；绝不监听 `before_agent_start` 改写 `systemPrompt`；子进程严格 `shell: false`；`models.json` 经 `proper-lockfile` 兼容目录锁与防 symlink 原子写入且永不落盘明文密钥/token；`daemon.json` 强制 loopback 校验且错误消息脱敏 bearer token。 | 在 `integrations/tea/**` 或 `npm/tea-ai/**` 中引入第三方 npm 依赖、使用 `shell: true`、监听 `before_agent_start` 或将明文 token 写入 `models.json`（`tea-guard.yaml`: `tea-ext-zero-npm-deps`, `tea-ext-no-shell-true`, `tea-ext-no-before-agent-start`）。 |

## 跨切面架构不变量

以下红线适用于仓库内所有已落地及后续新增代码：

1. **零 CGO 静态单二进制**：`CGO_ENABLED=0 go build ./cmd/tea-ai` 必须可在无 C 编译器环境下跨平台编译通过；禁止引入 `github.com/mattn/go-sqlite3` 等 CGO 依赖（SQLite 仅允许零 CGO 的 `modernc.org/sqlite`）。
2. **零明文密钥落盘与 Fail-Closed**：`config.yaml` 的密钥字段仅允许白名单引用语法（`${ENV_VAR}`、`vault:<id>` 或显式 `none`，其中非 loopback 上游使用 `none` 须显式声明 `allow_unauthenticated_remote: true`），严禁写入明文 API Key 或客户端 Secret；默认加密 Vault 依赖 OS Keychain 存储 256-bit 主密钥 + 本地 `0600` ChaCha20-Poly1305 密文库，无头环境仅允许显式 opt-in `encrypted-file`（Argon2id + ChaCha20-Poly1305）或环境变量，严禁静默明文回退或在检测到其他后端密文库时静默分裂建库。
3. **上游边界纯净化**：核心网关仅对接标准 API Key 与兼容 HTTP 端点（含多 Key 池化与 Coding Plan），不内置第三方订阅 OAuth/CLI 逆向、不引入外部 JS/Bun 插件运行时、不改写第三方 Agent 配置文件。
4. **默认本机安全边界与凭证隔离**：守护进程默认仅绑定 loopback（`127.0.0.1` / `::1`）；所有管理与代理路由对未鉴权请求 Fail-Closed，生成的本机 bearer token 仅写入 `0600` 元数据文件，绝不输出至 stdout、stderr 或日志；代理转发至上游前必须无条件剥离客户端入站鉴权头（`Authorization`、`x-api-key`、`x-goog-api-key`）与入站 query `key`，绝不将客户端/本机网关 token 泄漏给上游。
5. **`@futuretea/tea` 集成卫生**：`integrations/tea/` 与 `npm/tea-ai/` 必须零 npm 运行时依赖（仅用 `node:*` 内置模块）、子进程调用严格 `shell: false`、禁止在 `before_agent_start` 中改写 `systemPrompt` 以避免破坏 Prompt Cache，且禁止向 `models.json` 写入明文密钥或本机 token。
