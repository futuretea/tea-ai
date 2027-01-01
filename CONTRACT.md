# `tea-ai` 仓库架构与原语契约

本文件定义 `github.com/futuretea/tea-ai` 的规范性模块边界、唯一原语闸口与跨切面不变量。任何变更若修改模块分层边界、持久化格式或安全原语，**MUST** 在同一次改动内同步更新本文件。

> 全部模块分层与安全原语由 [tea-guard.yaml](./tea-guard.yaml) 与 `.tea-guard/tests/` 静态门禁强制校验；后续任何改动边界或新增原语须同次更新本文件。

## 模块边界与依赖方向

`tea-ai` 采用严格 5 层单向依赖架构（仅允许高向低导入：`interface` → `gateway` → `protocol` → `storage` → `foundation`），由 [tea-guard.yaml](./tea-guard.yaml) 与 `go list` 静态门禁强制校验。禁止任何向上导入或目录级循环依赖。

```mermaid
flowchart TD
    CMD["cmd/tea-ai<br/>薄 CLI 入口（无业务逻辑）"]
    IFACE["interface 层<br/>internal/cli · internal/daemon · internal/webui<br/>命令分发 · 本地单实例守护进程 · 内嵌 Web UI"]
    GW["gateway 层<br/>internal/gateway · ratelimit · quota<br/>鉴权 · 路由/冷却/亲和 · 限流/软上限 · 预算 · WS · 观测"]
    PROTO["protocol 层门面<br/>internal/protocol<br/>原生直通 · 凭据剥离 · HoldWriter · UsageSniffer · WS"]
    IR["protocol/ir 叶子<br/>internal/protocol/ir<br/>四协议星型中心 IR（纯 stdlib，仅 protocol 可导入）"]
    STORE["storage 层<br/>internal/config · internal/vault · internal/catalog · internal/store<br/>YAML 配置 · 加密密钥库 · 模型目录 · 零 CGO SQLite WAL 账本"]
    FOUND["foundation 层<br/>internal/foundation · internal/paths · internal/redact<br/>错误与退出码 · 私有目录/ACL · 全局 Secret 脱敏"]

    CMD --> IFACE & GW & PROTO & STORE & FOUND
    IFACE --> GW & PROTO & STORE & FOUND
    GW --> PROTO & STORE & FOUND
    PROTO --> IR & STORE & FOUND
    STORE --> FOUND
```

### 允许的包导入规则

- **`foundation` 层**（`internal/foundation`, `internal/paths`, `internal/redact`）：叶子包，**禁止**导入任何其他 `internal/**` 包（`foundation-is-leaf`）。
- **`storage` 层**（`internal/config`, `internal/vault`, `internal/catalog`, `internal/store`）：仅允许导入 `foundation` 层与同层声明的无环包（如 `catalog` 读 `config` DTO），禁止导入 `protocol`、`gateway`、`interface` 或 `cmd`（`storage-no-upper-layers`）；`modernc.org/sqlite` 仅允许在 `internal/store/**` 中导入（`sqlite-import-only-in-store`）。
- **`protocol` 层**（`internal/protocol`, `internal/protocol/ir`）：仅允许导入 `foundation` 层与 `storage` 层（`internal/config` 端点规范化与鉴权头辅助，`protocol-no-upper-layers`）；其中 `internal/protocol/ir` 为纯标准库叶子子包（零内部及第三方导入，`ir-is-stdlib-leaf`）且仅允许 `internal/protocol` 直接导入（其余所有 `internal/**` 与 `cmd/**` 均禁止绕过 `internal/protocol` 门面直接导入 `internal/protocol/ir`，`protocol-ir-only-in-protocol`）；负责 HTTP 协议原生直通、中心 Star-IR 四协议互转、字节级改写、入站凭据剥离、四协议入站信号单遍检查（`inspect.go`）、`ModelRef` 思考后缀门面（`types.go`）、上游端点构建（`endpoint.go`）与流式旁路嗅探，不持有守护进程生命周期或 CLI 状态。
- **`gateway` 层**（`internal/gateway`, `internal/gateway/ratelimit`, `internal/gateway/quota`）：仅允许导入 `protocol`、`storage` 与 `foundation` 层（**禁止直接导入** `internal/protocol/ir`，全部线协议检查、端点组装与 `ThinkingSpec`/`ModelRef` 经 `internal/protocol` 门面完成；其中 `internal/gateway/ratelimit` 为同层无环子包负责上游账号并发/RPM/最小间隔节流/同出口同时活跃账号 FIFO 限流，`internal/gateway/quota` 为同层无环子包负责上游账号级 5h 滚动请求与 UTC 日请求/Token 软上限预占与 SQLite 冷加载恢复）；负责恒定时间入站鉴权、多级模型解析、无串 Key 路由、`/v1/responses` 原生 WebSocket 透传与 `/v1/models` 聚合，禁止导入 `interface` 或 `cmd`（`gateway-no-interface-layers`）。
- **`interface` 层**（`internal/cli`, `internal/daemon`, `internal/webui`）：`internal/cli` 与 `internal/daemon` 允许导入 `gateway`、`protocol`（不含 `internal/protocol/ir`）、`storage`、`foundation`，**禁止**导入 `cmd/**`（`interface-no-cmd`）；HTTP 处理器不得绕过 `storage`/`gateway` 抽象直接操作底层存储或密钥文件；`internal/webui` 为纯标准库静态资源叶子包，仅内嵌静态资源并附加严格安全响应头，禁止导入任何其他 `internal/**`、`cmd/**` 或第三方 Go 包（`webui-is-leaf`）。
- **`cmd/tea-ai`**：仅做参数解析与顶层装配，不承载核心业务逻辑，且禁止绕过 `internal/protocol` 直接导入 `internal/protocol/ir`。
- **JS/TS 扩展与打包目录**（`integrations/tea/`, `npm/tea-ai/`, `scripts/`）：依赖方向严格单向为 `scripts/` → `npm/tea-ai/` 与 `integrations/tea/`；`integrations/**` 与 `npm/**` 禁止导入 `scripts/**`（含测试文件），且三者之间及目录内部均禁止目录级与文件级循环依赖（`tea-guard.yaml`: `acyclic-js-packages`、`acyclic-js-files`、`runtime-js-no-scripts`）。

## 既有原语与唯一闸口

下表索引全部唯一原语与静态门禁；复杂原语的完整不变量见紧随其后的「核心原语细则」。

| 原语 | 唯一入口文件 | 核心不变量摘要 | 禁止绕过与门禁规则 |
| --- | --- | --- | --- |
| `private-dirs` | `internal/paths/paths.go` (`EnsurePrivateDir`, `RefuseSymlink`), `fs_{unix,windows}.go` | 拒绝 symlink/reparse point，强制 Unix `0700` 与当前有效 UID 校验（Windows 执行 reparse-point 校验，owner DACL 留作后续增强）。 | 在 `internal/paths/**` 外直接调用 `os.Mkdir`/`os.MkdirAll`（`primitives: private-dirs`）。 |
| `atomic-write` | `internal/paths/paths.go` (`AtomicWriteFile`), `fs_{unix,windows}.go` | 拒绝 symlink 目标与父目录，同目录 `0600` 临时文件 + `Sync` + 原子替换（Unix `os.Rename` / Windows `MoveFileEx`）。 | 在 `internal/paths/**` 外直接调用 `os.WriteFile`（`primitives: atomic-write`）。 |
| `private-rolling-log` | `internal/paths/logfile.go`, `internal/foundation/logger.go` | 单写者 `0600` 滚动日志（`10 MiB × 3` 备份）与全类型 Secret 脱敏 `slog` 句柄（详见下方细则）。 | 在 `internal/paths/**` 外调用 `os.OpenFile`/`os.Create`（`primitives: private-rolling-log`），锁前持持久化日志句柄，或绕过 `NewRedactedLogger`。 |
| `file-lock` | `internal/paths/lock_{unix,windows}.go` (`AcquireFileLock`, `(*FileLock).Unlock`) | 跨平台排他内核锁（`unix.Flock` / `windows.LockFileEx`），拒绝 symlink，幂等释放。 | 在 `internal/paths/**` 外直接调用 `unix.Flock` / `windows.LockFileEx`（`primitives: file-lock`）。 |
| `subprocess-env-scrub` | `internal/paths/paths.go` (`SensitiveEnvVars`, `ScrubSensitiveEnv`) | 启动子进程前大小写不敏感剥离 `TEA_AI_VAULT_PASSPHRASE`、`TEA_AI_VAULT_PASSPHRASE_FILE`、`TEA_AI_API_KEY`、`TEA_AI_MANAGEMENT_SECRET`（区别于服务端 `${TEA_AI_SERVER_MANAGEMENT_SECRET}`）。 | 直接继承 `os.Environ()` 启动后台子进程而不经 `ScrubSensitiveEnv`。 |
| `secret-redaction` | `internal/redact/redact.go` (`Text`, `Registry`, `SecretString`) | 脱敏 PEM 私钥、认证头、`?key=`、JSON 密钥字段、厂商 token 前缀及注册字面量（`>= 6` 字节）；`SecretString` 屏蔽 `fmt`。 | 将原始密钥直接写入 stderr、日志或错误文本而不经 `redact.Text` / `Registry`。 |
| `outbound-http-client` | `internal/foundation/httpclient.go`, `utls.go`, `utls_h2.go`, `utls_proxy.go` | 禁跨源重定向、按 `(proxyKey, scope, tlsFingerprint)` 隔离连接池、白名单纯 Go uTLS 与严格证书校验（详见下方细则）。 | 在 `httpclient.go` 外构造 `http.Client` 或调用 `http.DefaultClient`/`Get`/`Post`（`primitives: outbound-http-client`）。 |
| `trusted-proxy-cidr` | `internal/config/validate.go` (`ParseTrustedProxyPrefix`) | 拒绝空项、IPv6 `%zone`、`/0` 通配与 IPv4-mapped `<= /96`，规范化合法 IPv4-mapped `/97..128` 为掩码后 IPv4 前缀。 | 在 `validate.go` 外直接调用 `netip.ParsePrefix`/`MustParsePrefix`/`net.ParseCIDR`（`primitives: trusted-proxy-cidr`）。 |
| `forwarded-ip-gate` | `internal/daemon/ipban.go` (`resolveClientIP`, `parseForwardedHopIP`) | 仅在 TCP 对端命中 `server.trusted_proxies` 时取 `X-Forwarded-For` 最右非可信跳（支持 `IP`/`IP:port`，拒 `%zone`）；严禁信任 `X-Real-IP`。 | 在 `ipban.go` 外读取 `X-Forwarded-For` 或在任意生产代码读取 `X-Real-IP`（`primitives: forwarded-ip-gate`, `safety/no-x-real-ip-trust`）。 |
| `sse-response-headers` | `internal/protocol/passthrough.go` (`WriteSSEHeaders`) | 保障 `Content-Type: text/event-stream` 并无条件输出 `X-Accel-Buffering: no`，防反代缓冲卡流。 | 在 `passthrough.go` 外直接写入 `Content-Type: text/event-stream`（`primitives: sse-response-headers`）。 |
| `config-store` | `internal/config/{config,cas,presets,validate,validate_server,validate_routing,refs,yaml_preserve}.go` | `KnownFields(true)`、`KeyRef` 白名单、端点后缀校验、Coding Plan 防封默认、排他锁原子写与 `ETag` CAS（详见下方细则）。 | 绕过 `LoadFile`/`SaveFile`/`SaveRawCAS`/`UpdateFile` 写配置、写明文 API Key 或带凭据 `proxy_url`。 |
| `vault-access` | `internal/vault/{vault,resolver,passphrase,crypto,keychain_*}.go` | OS Keychain 主密钥 + `0600` XChaCha20-Poly1305 或显式 Argon2id `encrypted-file`，冲突/缺失 Fail-Closed（详见下方细则）。 | 在 `internal/vault/**` 外调用钥匙串或引入明文回退存储（`primitives: vault-access`, `safety/no-plaintext-credential-store`）。 |
| `sqlite-open-gate` | `internal/store/{sqlite,migrate,retention,keys,queries}.go` | 唯一零 CGO `modernc.org/sqlite` WAL 入口、版本迁移、预算守恒老化归档与 SHA-256 客户端密钥（详见下方细则）。 | 在 `internal/store/**` 外 `sql.Open("sqlite...")`、引入 CGO 驱动、绕过 `PruneUsage` 删明细或 WAL 写事务用 `BEGIN DEFERRED`（`primitives: sqlite-open-gate`, `no-cgo-sqlite-driver`）。 |
| `budget-and-observability` | `internal/gateway/{auth_budget,observability}.go`, `internal/daemon/ipban.go` | 多窗口原子 Reserve-Settle 预算、`CanGenerate()` 显式白名单、严格双平面隔离、白名单元数据 SSE 与 IP Ban（详见下方细则）。 | 绕过 `BudgetManager`、弱化 `CanGenerate()`、跨平面放行凭据、在 `/v1/tea-ai/events` 透传正文/密钥或未 opt-in 开放非 loopback。 |
| `inbound-cred-strip` | `internal/protocol/{passthrough,hold,types,sse_relay,websocket,inspect,endpoint,payload,rewrite}.go` | 剥离入站凭据与反代/隧道/浏览器边界头、有界 `gzip`/`zstd` 解压、原生 WS 透传、两段式不中断 `HoldWriter` 与 `passthrough_only` 隔离（详见下方细则）。 | 绕过 `Forward`/`ForwardAttempt`/`DialUpstreamWebSocket`/`BuildUpstreamEndpoint` 直接透传原始 `r.Header` 或 `r.URL.RawQuery`。 |
| `star-ir-translation` | `internal/protocol/ir/{translate,thinking,toolid,cache_control}.go` | 四协议经纯 stdlib 中心 Star-IR 双向互转（`TranslateRequest`, `TranslateResponse`, `NewStreamTranslator`）；可逆 `tea_tid_v1_` Tool ID、`thoughtSignature` 按发行方隔离、Anthropic `cache_control` 禁挂 `thinking`/空文本且总数 `<= 4`（支持 `1h→5m` 400 自动降级重试）。 | 在 `gateway` 硬编码两两协议拼接转换绕过 Star-IR，或跨厂商透传未隔离 `thoughtSignature`。 |
| `cooldown-affinity-router` | `internal/gateway/{cooldown,classify,reset_hint,router,affinity,state_store,stats,execute,websocket}.go`, `ratelimit/{limiter,pacing}.go`, `quota/guard.go` | 双层 `ExecutionSeq` 持久化冷却、硬隔离 `noProbe`、WS/SSE 错误闭环、5h/24h 软上限与本地 FIFO 限流、Prompt Cache 亲和（详见下方细则）。 | 绕过 `ProxyPool.ClientForProfile` 建客户端、绕过 `recordCandidateCooldown` 漏发冷却遥测、本地限流/软上限污染冷却、探活硬隔离账号或每请求同步写 `affinity.json`/`cooldowns.json`。 |
| `daemon-lifecycle` | `internal/daemon/{runtime,logging,daemon,config_api,ipban,watcher,client,meta}.go`, `internal/gateway/{gateway,observability}.go`, `internal/webui/webui.go` | Loopback 优先、`allow_remote` 伴随控制端口隔离、`ValidateManagementSecret`、单写者日志、有序停机排空与 `/_internal/*` + `/ui/` 防护（详见下方细则）。 | 未经 `allow_remote` 绑定非 loopback、绕过 `WithLocalDaemonChannel`/`ValidateManagementSecret`、锁前开持久化日志、包装 `ResponseWriter`、`Probe`/`logs` 抢锁、无 `If-Match` 写配置或热重载校验失败覆盖活跃快照。 |
| `tea-ext-hygiene` | `integrations/tea/{tea-ai-ext,models-json,fs-atomic,daemon-client}.ts`, `npm/tea-ai/{targets,index,bin/tea-ai}.mjs` | 零 npm 运行时依赖、禁 `before_agent_start`、禁 `shell: true`、防 symlink 原子写 `models.json` 且永不落盘明文凭据（详见下方细则）。 | 引入第三方 npm 依赖、`shell: true`、`before_agent_start`、明文 token 写 `models.json`、反向导入 `scripts/**` 或循环依赖（`tea-ext-zero-npm-deps`, `tea-ext-no-shell-true`, `tea-ext-no-before-agent-start`, `acyclic-js-packages`, `acyclic-js-files`, `runtime-js-no-scripts`）。 |

## 核心原语细则

### `private-rolling-log`

- **入口符号**：`internal/paths/logfile.go`（`LogPath`, `OpenRollingLogFile`, `AppendPrivateLogLine`, `ReadLogTail`），`internal/foundation/logger.go`（`NewRedactedLogger`, `ParseLogLevel`, `NewRequestID`, `WithRequestID`, `RequestIDFromContext`）。
- **单写者与反 symlink 轮转**：默认 `10 MiB × 3` 备份（约 `40 MiB` 封顶）；打开与轮转前先对主路径及全部 `.1..N` 备份预检反 symlink 再关闭句柄（不留 `file == nil` 悬空态），打开已有文件加固 `0600`，跨平台走 `atomicReplaceFile`；锁前失败（除 `ErrAlreadyRunning`）与无活跃 `Server` 的 panic 仅走一次性 `AppendPrivateLogLine` 写完即关。
- **全类型脱敏与动态调级**：`NewRedactedLogger` 对 `slog` 消息、预绑定属性、`KindGroup`、`KindLogValuer`（深度上限 8 且防 panic）及全部 `KindAny`（含 `error`/`[]byte`/`Stringer`/struct）全量脱敏，支持 `slog.LevelVar` 无锁动态调级。

### `outbound-http-client`

- **入口符号**：`internal/foundation/httpclient.go`（`NewOutboundHTTPClient`, `DefaultOutboundHTTPClient`, `OutboundClientPool`, `NewOutboundClientPool`, `(*OutboundClientPool).ClientForScope`, `(*OutboundClientPool).ClientForProfile`, `(*OutboundClientPool).Reset`, `NormalizeProxyKey`, `ParseProxyURL`），`internal/foundation/utls.go`（`ParseTLSFingerprint`, `NormalizeTLSFingerprint`），`internal/foundation/utls_h2.go`，`internal/foundation/utls_proxy.go`。
- **重定向与连接池隔离**：强制 `http.ErrUseLastResponse` 禁止跨源重定向；无自定义配置复用 `http.DefaultTransport` 避免连接与 goroutine 泄漏；`OutboundClientPool` 按 `(proxyKey, scope, tlsFingerprint)` 隔离每账号独立传输层（`Reset()` 在重载/换 Key 时切换全新 TLS 会话）并保留自定义 `BaseTransport`（仅克隆 `*http.Transport` 否则 Fail-Closed，空代理无 uTLS 保持回退 `base`）。
- **纯 Go uTLS 与代理安全**：可选 `tls_fingerprint` 白名单（`chrome`/`firefox`/`safari`/`ios`/`edge`/`random`/`none`，非法值 Fail-Closed）支持 HTTP/2+gzip 透明解压与过期连接自动重拨、HTTP/1.1 回落、WebSocket 101 升级（裁减 ALPN 为 `http/1.1` 并剥离 h2 ALPS）、继承 `baseTr.Proxy` 与 `RootCAs`/`MinVersion` 的有界超时 HTTP/HTTPS CONNECT 与 SOCKS5/SOCKS5h 代理隧道、3 态原子无竞态非截断式 `ResponseHeaderTimeout`、严格证书校验（严禁 `InsecureSkipVerify`）及 `CloseIdleConnections()` 平滑排空不强杀在途 SSE；`proxy_url` 禁内嵌凭据并要求非空主机名与 `http/https/socks5/socks5h`（非法值 Fail-Closed）。

### `config-store`

- **入口符号**：`internal/config/config.go`（`LoadFile`, `DecodeBytes`, `SaveFile`, `ResolveKeyRef`, `ResolveProviderKey`, `EffectiveLogLevel`, `EffectiveUsageRetentionDays`），`cas.go`（`ReadRawWithETag`, `SaveRawCAS`, `UpdateFile`），`presets.go`（`LookupPreset`, `ListPresets`, `IsCodingPlanPreset`, `LooksLikeLocalAggregator`, `ProviderConfig.Effective`, `ProviderConfig.EffectiveKeys`, `EndpointsConfig.BaseURL`, `NormalizeAnthropicBaseURL`, `ResolveAuthHeader`），`validate.go`（`ParseKeyRef`, `ValidateProvider`, `ParseTrustedProxyPrefix`），`validate_server.go`，`refs.go`（`VaultSecretIDs`, `EnvRefNames`），`validate_routing.go`（`ParseGroupMember`），`yaml_preserve.go`。
- **严格校验与三态语义**：`KnownFields(true)` 校验 `server.log_level`（`debug|info|warn|error`）、三态 `server.usage_retention_days`（省略默认 `90`、显式 `0` 禁用、`>= 35` 自定义并拒绝负数与 `1..34`）、`keys[]` 三态覆盖（`priority`/`proxy_url`/`tls_fingerprint`/`disable_cooling`/`max_concurrency`/`max_rpm`/`min_interval_ms`/`max_5h_requests`/`max_rpd`/`max_day_tokens`）、Provider 级限流与软上限、`passthrough_only`、`proxy_url` 禁凭据、`server.trusted_proxies` 禁 `/0`、`groups` 含 `bootstrap_timeout_seconds: -1`、`routing` 含 `response_header_timeout_seconds`（`0`=默认 300s、`-1`=禁用）与 `queue_timeout_seconds`。
- **预设与持久化**：`KeyRef` 白名单禁止任意明文入盘；`ValidateProvider()` 拒绝 `endpoints.{chat,responses,anthropic}` 尾随重复动作路径（`/chat/completions`、`/responses`、`/messages`、`/messages/count_tokens`），展开预设端点与 Coding Plan（`kimi-code`/`zhipu-coding`/`ark-coding`）开箱防封默认（`max_concurrency: 2`、`accounts_at_once: 1`、`min_interval_ms: 300`；5h/24h 软上限与 `tls_fingerprint` 默认关闭），并拒绝未显式 `allow_unauthenticated_remote: true` 的非 loopback `none`；`tea-ai provider add` 对命中的本地聚合代理自动开启 `passthrough_only: true`（可 `--passthrough-only=false` 覆盖）；`SaveFile`/`SaveRawCAS`/`UpdateFile` 均在 `config.yaml.lock` 排他锁下原子写入 `0600`（`SaveRawCAS` 强校验 `If-Match` ETag 与落盘前预检，`UpdateFile` 消除 CLI 并发丢更新）。

### `vault-access`

- **入口符号**：`internal/vault/vault.go`（`Open`, `OpenReadOnly`, `DeleteIfPresent`），`resolver.go`（`SecretResolver`, `NewSecretResolver`），`passphrase.go`（`ResolveMode`, `ResolvePassphrase`, `FilePath`, `CheckBackendConflict`），`crypto.go`，`keychain_*.go`。
- **加密后端与只读安全**：默认 OS Keychain 存单 256-bit 主密钥 + `0600` XChaCha20-Poly1305 `keychain-vault.enc`（macOS 经 `security -i` stdin + 5s 超时，Linux 经 `secret-tool`，Windows 经 `CredReadW`/`CredWriteW`）；首次建库经 `vault.lock` 串行化二次查验，内存缓存经 `os.SameFile`+反 symlink 校验，`ReadOnly`/`OpenReadOnly` 严禁写钥匙串或落盘，`Delete`/`DeleteIfPresent` 对不存在的密钥或未建库路径幂等无写且不建主密钥，`SecretResolver` 延迟只读打开、仅按已启用 `vault:` 引用预热并对所有解析密文自动注册 `Redactor`；显式 `encrypted-file` 使用 Argon2id + XChaCha20-Poly1305；主密钥丢失、钥匙串不可用或双密文库冲突均 Fail-Closed（退出码 `4`）。

### `sqlite-open-gate`

- **入口符号**：`internal/store/sqlite.go`（`DBPath`, `Open`, `RecordUsageAsync`, `Flush`, `Close`），`migrate.go`（`CurrentSchemaVersion`），`retention.go`（`PruneUsage`, `EffectivePruneCutoff`），`keys.go`，`queries.go`（`KeyWindowTotals`, `UpstreamWindowStats`）。
- **连接、迁移与预算守恒清理**：反 symlink、`0700` 父目录、`0600` DB、WAL、`busy_timeout(5000)`、单写连接；`PRAGMA user_version` 幂等迁移（`v2` 只读零写锁快退、`>2` 透传 `ExitUsage` Fail-Closed、`<2` 显式 `BEGIN IMMEDIATE` 升级 `v0→v1→v2` 为 `client_keys` 增设 `archived_tokens`/`archived_usd`）；热路径经有界通道异步批量事务落盘；`PruneUsage` 经 `writerLoop` 串行且显式 `BEGIN IMMEDIATE` 单 ACID 事务将待删 `usage_events` 先归档累加至 `client_keys.archived_{tokens,usd}` 再删除（硬保护截止时间早于当前自然月与 7 日周窗且 `retention >= 35` 天，`0` 安全 no-op，`Open` 不自动删数据）；`KeyWindowTotals` 单条 SQL 原子合并 `archived_*` 与未删明细（消除跨查询快照撕裂）且与 `UpstreamWindowStats` 查询前同步 `Flush()`，停机全量 Flush；客户端 API Key 仅存 SHA-256 哈希绝不明文落盘。

### `budget-and-observability`

- **入口符号**：`internal/gateway/auth_budget.go`，`internal/gateway/observability.go`，`internal/daemon/ipban.go`。
- **预算与双平面隔离**：多窗口（日/周/月/总 Token 与 USD）及并发上限原子 Reserve-Settle 预算门禁（账本故障 Fail-Closed）；`CallerIdentity.CanGenerate()` 采用显式 Fail-Closed 白名单（仅 `local`/`user`/`admin` 放行，`nil`/`readonly`/未知角色一律拒绝）；严格双平面隔离（`management_secret` 绝不进入 `/v1/*` 推理或观测，`tea_sk_*` 含 `--role admin` 绝不进入 `/_internal/*`）；`gateway.Handler` 暴露 `ServeControl{Status,Usage,Events}` 供受信任控制面委托；`/v1/tea-ai/events` 仅广播白名单元数据事件支持 `Last-Event-ID`；远端共享需显式 `server.allow_remote: true`，管理鉴权 5 次失败封禁 IP 30 分钟，无管理密钥或显式启用 Safe Mode 时禁止远端管理写操作。

### `inbound-cred-strip`

- **入口符号**：`internal/protocol/passthrough.go`（`ReadInboundBody`, `CopySanitizedRequestHeaders`, `Forward`），`hold.go`（`ForwardAttempt`），`types.go`（`attemptCommitter`, `CapInlineErrorBody`），`sse_relay.go`，`websocket.go`（`IsWebSocketUpgrade`, `AcceptResponsesWebSocket`, `BuildUpstreamWebSocketHeaders`, `DialUpstreamWebSocket`, `RelayResponsesWebSocket`），`inspect.go`（`InspectInboundRequest`），`endpoint.go`（`BuildUpstreamEndpoint`, `SelectUpstreamProtocol`, `ValidateUpstreamModel`），`payload.go`，`rewrite.go`（`StripQueryAuth`）。
- **凭据/边界头剥离与编解码**：无条件剥离入站 `Authorization`、`x-api-key`、`x-goog-api-key`、hop-by-hop 头、反代/隧道/托管/浏览器边界头（`X-Forwarded-*`、`X-Real-IP`、`X-Client-IP`、`X-Original-Forwarded-For`、`X-Cluster-Client-IP`、`Fastly-Client-IP`、`Fly-Client-IP`、`X-Azure-ClientIP`、`X-Arr-Log-Id`、`Forwarded`、`Via`、`Cdn-Loop`、`CF-*`、`Tailscale-*`、`X-Hc-*`、`X-Envoy-*`、`X-Proxy-*`、`X-Vercel-*`、`X-Fly-*`、`X-Railway-*`、`X-Render-*`、`X-Nginx-*`、`X-Tea-*`、`Sec-*`、`True-Client-IP`、`Cookie`、`Origin`、`Referer`）、`Accept-Encoding` 及 query `key=`；不伪造 `Accept-Encoding: identity`（由 Go `http.Transport` 自动发送标准 `gzip` 并透明解压以保明文嗅探）；入站支持有界 `gzip`/`x-gzip` 与纯 Go 零 CGO `zstd` 解压（压缩线与解压后双上限防解压炸弹）；入站无 `User-Agent` 时显式抑制 Go 默认 `Go-http-client/1.1`；Anthropic 上游保留具体 `Accept`、仅将纯通配 `Accept: */*` 规范化为 `application/json, text/event-stream`，并在非 `passthrough_only` 时剥离 `Anthropic-Beta` 中的 `oauth-*` 标记。
- **透传、WebSocket 与两段式不中断超时**：`GET /v1/responses` 与 `GET /responses` 原生 WebSocket 透传经 `AcceptResponsesWebSocket` / `DialUpstreamWebSocket`（复用 `OutboundClientPool.ClientForScope`）与 `RelayResponsesWebSocket` 保留 Codex 头、改写每轮 `response.create` 顶层 `"model"`、旁路嗅探用量并在停机时排空；经 `BuildUpstreamEndpoint` 复用 `config` 单源端点规范化与鉴权头规则仅注入目标 Provider 解析凭据；四协议入站流式/会话（含 Codex `Session_id`/`Thread-Id`、OpenCode/Kilo/DeepSeek/CommandCode 与 Claude Code 2.x JSON `metadata.user_id.session_id`）/前缀信号由 `InspectInboundRequest` 单遍解析；全部 SSE 响应附加 `X-Accel-Buffering: no`；已提交 SSE 与 HTTP 200 内联错误经 `CapInlineErrorBody` 有界回传 `Result.InlineErrorBody`；同协议零开销直通，跨协议走 `internal/protocol/ir` 星型中心 IR；`passthrough_only` 上游严禁静默跨协议翻译与 Anthropic `1h→5m` 静默重放，且不触发默认 20s 提前刷出、不截短上游 `Retry-After` 并对 429/配额错附加 `X-Should-Retry: false`；响应头到达前由 `ResponseHeaderTimeout`（默认 `300s`，`routing.response_header_timeout_seconds` 可配/`-1` 禁用）兜底死上游并故障转移，收到 HTTP 200 SSE 响应头后 `HoldWriter` 在首个实质输出或 `48 帧 / 1 MiB` 前零字节缓冲，到达 `bootstrap_timeout` 时仅在单互斥锁下提交响应头并刷出已缓冲帧而**不取消健康慢思考上游连接**。

### `cooldown-affinity-router`

- **入口符号**：`internal/gateway/{cooldown,classify,reset_hint,router,affinity,state_store,stats,execute,websocket}.go`，`internal/gateway/ratelimit/{limiter,pacing}.go`，`internal/gateway/quota/guard.go`。
- **双层冷却与硬隔离**：双层（`key` + `key/model`）单调 `ExecutionSeq` 防 ABA 与同窗口并发 429 防雪崩，生产态对 429/529 施加加密随机 `+0..20%` 防惊群抖动，经共享防抖原子写入器持久化至 `0600` `$TEA_AI_HOME/cooldowns.json`（启动恢复未过期冷却/24h 隔离/`no_probe`、损坏降级、停机 flush）；封禁/停权/`TOS_VIOLATION`/`account_on_hold`/`invalid_grant` 进入 24h `KindDisabled` 硬隔离，`KindDisabled`、`KindAuthBilling`、`cloudflare_waf` 及显式长窗限流（`NoClientRetry=true`）标记 `noProbe` 禁兜底探测（全硬拦零上游命中、回传 `X-Should-Retry: false` + 精确 `Retry-After`，HTTP 返回 429/503，WS 返回隔离错误帧，`/v1/models` 自动跳过硬隔离账号）；识别 529 过载（30s→10m 退避）、404 模型不可用（5m→1h）、风控/AUP/Cloudflare WAF/上游 `X-Should-Retry: false` 与 503 TOS 池暂停并按 `SkipSameProvider` 阻断同厂商兄弟账号扩散；WS 终态 `error`/`response.failed`（每轮独立 `ExecutionSeq`、仅抽 `response.error`/`error` 子对象、不扫正文、不误冷却 `response.incomplete`）与已提交 SSE/HTTP 200 内联错误载荷（含错误后瞬断 TCP）经 `ClassifyHTTPFailure(0, ...)` 接入冷却闭环（保留 `context_overflow`/`content_refusal`/`client_error`/自定义 `stop` 规则不误冷却）；解析 `Retry-After`、`Retry-After-Ms`、`Anthropic-Ratelimit-Unified-*`、`X-Ratelimit-Reset-*` 及响应体 `resets_at`/`resets_in_seconds`/`retryDelay`（显式重置窗口最高尊重至 24h）；全部冷却失败路径经 `attemptSession` 与 `websocket.go` 统一调用 `recordCandidateCooldown` 收口并广播 `cooldown_change` 遥测；自定义 `request_scoped_errors` 正则按模式缓存编译。
- **软上限、本地限流、连接池与亲和**：`quota.Guard` 执行按 `(provider, key_id)` 的 `max_5h_requests`（5h 滚动窗）、`max_rpd` 与 `max_day_tokens`（UTC 日窗）原子 Reserve-Settle 软上限护栏（默认 0 关闭，SQLite `UpstreamWindowStats` 冷启动恢复、UTC 跨日清零且账本故障 Fail-Closed，单账号满额切兄弟号，全满返回 429 `upstream_quota_guard` + `X-Should-Retry: false` + 精确 `Retry-After` 且绝不记冷却，覆盖 HTTP 与 WS Turn 1/2+）；`ratelimit.Limiter` 执行按 Key `max_concurrency`、61s 滑窗 `max_rpm`、按 Key `min_interval_ms`（生产态 `+0..25%` 随机微抖动，覆盖 HTTP 与 WS 后续轮次）与按 `(provider, normalizedProxyURL)` 出口 `accounts_at_once` 限流（饱和即时切兄弟 Key，全饱和严格 FIFO 短排队至 `routing.queue_timeout_seconds` 默认 15s，超时返回 429 `upstream_capacity_limit` 且绝不记冷却）；`/messages/count_tokens` 与 `:countTokens` 仅走主选单候选、不推进轮询游标、不占限流/软上限且不污染生成冷却；`Handler` 仅暴露 `ResetCooldown` / `CooldownSnapshot`，`CloseEvents()` / `Close()` 在 `httpSrv.Shutdown` 前取消并排空劫持 WS 连接后 flush 亲和与冷却状态；`ProxyPool` 经 `OutboundClientPool.ClientForProfile` 按 `(proxy_url, provider/key, tls_fingerprint)` 隔离独立出站连接池（默认 `ResponseHeaderTimeout` 为 `300s`，热重载时 `Reset()`）；`affinity.json` 在 `auto` 模式下对显式会话 ID 与 `>=1024` 输入隐式缓存首轮均保粘性、LRU 封顶 `8192→4096`、60s 防抖经 `paths.AtomicWriteFile` 写 `0600` 且停机前 flush。

### `daemon-lifecycle`

- **入口符号**：`internal/daemon/runtime.go`（`StartManaged`），`logging.go`（`openManagedLogger`, `requestIDMiddleware`, `startRetentionPruner`），`daemon.go`（`Start`, `(*Server).Shutdown`, `(*Server).EffectiveSafeMode`, `(*Server).UpdateManagementConfig`），`config_api.go`（`ValidateManagementSecret`），`ipban.go`（`authorizeManagement`, `authorizeManagementWithCaps`），`watcher.go`（`StartConfigWatcher`），`client.go`（`Client`, `NewClient`, `NewClientFromHome`, `Probe`, `StopRunning`, `ReloadRunning`, `ResetCooldown`, `EnsureDetached`），`meta.go`（`IsLoopbackListenAddr`, `HealthStatus`），`internal/gateway/gateway.go`（`isLocalDaemonChannel`），`observability.go`（`StatusSnapshot`, `StatusCooldown`, `ServeControlStatus`, `ServeControlUsage`, `ServeControlEvents`），`internal/webui/webui.go`。
- **监听、控制面隔离与鉴权**：默认强制 loopback 监听（非 loopback 须显式 `server.allow_remote: true`）；任何 `allow_remote: true` 实例（含置于本机 Nginx/Caddy 反代后的 `127.0.0.1` 监听）均独立开设伴随 loopback 控制端口写入 `daemon.json`，主监听端口彻底禁用 `daemon.json` 本机 token、与控制端口隔离 IP Ban 桶并在无 `management_secret` 时自动启用 Safe Mode；`ValidateManagementSecret` 统一强制 `server.management_secret`（允许精确空串；非空去空白后须 `>= 16` 字符且严禁 `tea_sk_` 前缀）；`gateway.isLocalDaemonChannel` 在 `allow_remote: true` 下 Fail-Closed 强校验 `WithLocalDaemonChannel` 与 loopback 对端；运行期热重载拒绝变更 `server.allow_remote` 或 `server.listen`，且任意校验/密钥解析失败时必须保留原活跃 `Snapshot` 严禁覆盖；`GET /_internal/health` 零 SQLite 依赖；全部 `/_internal/*` 受恒定时间鉴权、IP Ban 与 Safe Mode 保护；`/ui/` 零外部 CDN 严格 CSP；不设切断长 SSE 的全局 `WriteTimeout`。
- **日志、保留期清理与有序停机**：`StartManaged` 仅在获取 `daemon.lock` 后唯一打开 `$TEA_AI_HOME/daemon.log` 持久化 `RollingLogFile`（锁前失败除 `ErrAlreadyRunning` 与顶层 panic 仅经 `paths.AppendPrivateLogLine` 写完即关），经 `EventHub` 锁外回调桥接白名单遥测、经独立 `OnAuthReject` 回调记录 `401`/`403` 鉴权与策略拒绝（带 `request_id` 且不经 `EventHub`、不落盘凭据/query）、记录热重载成功/失败与 IP Ban 告警，并托管 24h SQLite 保留期清理器（热重载动态更新 `slog.LevelVar` 与清理保留期）；`buildRootHandler` 最外层挂载不包装 `http.ResponseWriter` 的 `X-Request-Id` 中间件（保 SSE `Flusher` 与 WS `Hijacker`）；停机严格按 `onBeforeShutdown`（无阻塞 `gw.CloseEvents()` + `pruner.StopAsync()`）→ `httpSrv.Shutdown` → `onShutdown`（`watcher.Close()` → `pruner.Wait()` → `gw.Close()` → `st.Close()` → 停机日志 → `logFile.Close()`）执行；`waitHealthy` 超时仅摘录本次启动后的 `daemon.log` 诊断线索；只读 `Probe` 与 `tea-ai daemon logs` 均不抢 `daemon.lock`。

### `tea-ext-hygiene`

- **入口文件**：`integrations/tea/tea-ai-ext.ts`, `integrations/tea/models-json.ts`, `integrations/tea/fs-atomic.ts`, `integrations/tea/daemon-client.ts`, `npm/tea-ai/targets.mjs`, `npm/tea-ai/index.mjs`, `npm/tea-ai/bin/tea-ai.mjs`。
- **核心不变量**：`@futuretea/tea` 原生扩展与 5 平台 CLI 垫片仅依赖 `node:*` 内置模块（`npm/tea-ai/targets.mjs` 为零导入纯数据目标表，供 `npm/tea-ai/index.mjs` 与 `scripts/stage-npm-packages.mjs` 共用并随包发布）；绝不监听 `before_agent_start` 改写 `systemPrompt`；子进程严格 `shell: false`；`models.json` 经 `proper-lockfile` 兼容目录锁与防 symlink 原子写入且永不落盘明文密钥/token；`isGatewayInitialized` 识别 `$TEA_AI_CONFIG` 外部配置路径；`daemon.json` 强制 loopback 校验（含完整 `::ffff:127.0.0.0/8` IPv4-mapped loopback 范围并拒绝非 loopback）且错误消息脱敏 bearer token；运行时扩展与 npm 包模板严禁导入 `scripts/**` 且禁止目录级/文件级循环依赖。

## 跨切面架构不变量

以下红线适用于仓库内所有代码：

1. **零 CGO 静态单二进制**：`CGO_ENABLED=0 go build ./cmd/tea-ai` 必须可在无 C 编译器环境下跨平台编译通过；禁止引入 `github.com/mattn/go-sqlite3` 等 CGO 依赖（SQLite 仅允许零 CGO 的 `modernc.org/sqlite`）。
2. **零明文密钥落盘与 Fail-Closed**：`config.yaml` 的密钥字段仅允许白名单引用语法（`${ENV_VAR}`、`vault:<id>` 或显式 `none`，其中非 loopback 上游使用 `none` 须显式声明 `allow_unauthenticated_remote: true`），严禁写入明文 API Key 或客户端 Secret；默认加密 Vault 依赖 OS Keychain 存储 256-bit 主密钥 + 本地 `0600` ChaCha20-Poly1305 密文库，无头环境仅允许显式 opt-in `encrypted-file`（Argon2id + ChaCha20-Poly1305）或环境变量，严禁静默明文回退或在检测到其他后端密文库时静默分裂建库。
3. **上游边界纯净化**：核心网关仅对接标准 API Key 与兼容 HTTP 端点（含多 Key 池化与 Coding Plan），不内置第三方订阅 OAuth/CLI 逆向、不引入外部 JS/Bun 插件运行时、不改写第三方 Agent 配置文件。
4. **默认本机安全边界与凭证隔离**：守护进程默认仅绑定 loopback（`127.0.0.1` / `::1`）；所有管理与代理路由对未鉴权请求 Fail-Closed，生成的本机 bearer token 仅写入 `0600` 元数据文件，绝不输出至 stdout、stderr 或日志；代理转发至上游前必须无条件剥离客户端入站鉴权头（`Authorization`、`x-api-key`、`x-goog-api-key`）与入站 query `key`，绝不将客户端/本机网关 token 泄漏给上游。
5. **`@futuretea/tea` 集成卫生**：`integrations/tea/` 与 `npm/tea-ai/` 必须零 npm 运行时依赖（仅用 `node:*` 内置模块）、子进程调用严格 `shell: false`、禁止在 `before_agent_start` 中改写 `systemPrompt` 以避免破坏 Prompt Cache，且禁止向 `models.json` 写入明文密钥或本机 token。
