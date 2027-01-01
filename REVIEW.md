> **消费协议**：改代码前，从仓库根到当前包逐层读 `REVIEW.md`（近的覆盖远的）；设计敏感改动或触及架构/原语边界前，再逐层读 `CONTRACT.md`（先核对既有原语与唯一闸口，不得绕过）。Review 时按下方强制审查 pass 与仓库级严重级校准逐项核对，并对照 `CONTRACT.md` 查边界漂移与原语绕过。

# `tea-ai` 代码审查契约

**典型失败形态**：上游/客户端密钥泄漏或静默明文落盘、流式代理热路径静默截断或错误传播失真、破坏零 CGO 单二进制构建或绕过单向模块分层边界。

## 付过代价的坑

以下条目均源自本仓库真实开发与独立审查中拦截到的缺陷，改相关代码时必须逐项核对：

1. **流式/暂扣超时与响应提交的并发安全（两段式不中断）**：`HoldWriter` 响应头前由 `ResponseHeaderTimeout`（默认 `300s`）兜底死上游，收到 HTTP 200 SSE 响应头后的 `bootstrap_timeout` 仅在 `attemptCommitter` 单互斥锁保护下提交响应头并刷出已缓冲帧而**绝不取消健康上游上下文**；`finish()` 与 `snapshotUncommitted()` 必须在处理器返回前于同一互斥锁下置 `closed=true` 并停止计时器，杜绝计时器晚触发导致并发写 `ResponseWriter` 或处理器返回后写盘。
2. **多优先级桶共享策略状态导致饥饿**：`Router` 对 `rotate` / `weight` 的游标与信用表必须按 `(scope, priority)` 分桶隔离，禁止不同 priority 桶覆写同一 `lastID[scope]`；当 `affinityTarget` 命中健康候选时不得白消耗主桶轮询/加权状态，也不得在低优先级备桶上提前调用 `MarkProbed`。
3. **热重载原子快照的完整性与空文件防御**：`ConfigWatcher` 必须只读一次原始字节同时用于 SHA-256 去重与 `config.DecodeBytes` 校验；强制重载遇到 0 字节文件必须报错而非回退为 `DefaultConfig()`；含 `vault:` 引用时必须校验所有已启用 Key 的密文均真实可读后才 `Snapshot.Store`。
4. **URL 校验错误回显凭据与管理端点吞错**：校验 `proxy_url` / `endpoints.*` 时必须在任何字符串插值前先拦截 `@` / `u.User != nil` 防止畸形 URL 将明文密码回显到错误消息；管理端 JSON 请求体解析仅忽略 `io.EOF`，任何畸形 JSON 必须返回 `400` 禁止静默落入全量通配操作。
5. **非健康响应误刷冷却与健康态误推 `recoveredSeq`**：`ExecutionSeq` 的 `recoveredSeq` 仅在退出冷却态时推进，避免健康请求间的快慢竞态压掉真实失败；终选候选的 3xx/HTTP 200 流内错误不得触发 `RecordSuccess` 或写入亲和表。
6. **共享配置快照的 Payload 并发深拷贝**：`ApplyPayloadRules` 注入来自共享 `*config.Config` 快照的 `default`/`override` 值前必须递归深拷贝 `map[string]any`/`[]any` 并排序键序，严禁把快照内嵌套 map 直接写入请求对象后被后续 `override`/`filter` 原地篡改引发并发 map crash。
7. **跨协议流式错误与发行方签名隔离**：全部 4 个流式解码器（含 OpenAI Chat 与 Gemini）必须在 `EventStart` 前检查 `error` 字段并产出 `EventError`，全部 4 个编码器收到 `EventError` 后置 `done=true` 禁止 `handleEOF` 追加虚假成功尾帧；Anthropic 出站请求必须省略无合法 Anthropic 签名的跨协议 `thinking` 块，Gemini 仅在 `thought: true`（或纯签名无文本）时判为思考块以免吞掉带 `thoughtSignature` 的正文。
8. **预算 Reserve-Settle、远端控制面与停机排空**：USD 预算 `Reserve` 必须按候选最高价估算非零预占并在 `estUSD==0` 时严守 `>= cap` 防满额绕过；冷加载/跨日重载必须先 `store.Flush()`；客户端流中取消/断连仍须按已观测或预估消耗结算预算；`netip.ParseAddr` 判定 loopback 或 IP Ban 必须 `.Unmap()`；非 loopback 监听须将通配地址映射为 loopback（或开伴随 loopback 控制端口）以守住 `daemon.json` 本机不变量；停机前必须先关闭长驻 `/v1/tea-ai/events` SSE 再 `httpSrv.Shutdown`。
9. **反代 loopback 隔离与聚合上游透明直通**：`allow_remote: true` 即使监听 `127.0.0.1`（置于本机 Nginx/Caddy 后）也必须开设独立控制端口，主监听严禁接受 `daemon.json` token 或与控制端口共享 IP Ban 桶；`X-Forwarded-For` 仅允许在 TCP 对端命中 `server.trusted_proxies` 时取最右非可信跳；转发上游前剥离 `X-Forwarded-*`/`Cookie`/`CF-*` 并在入站缺省 `User-Agent` 时抑制 Go 自动注入 `Go-http-client/1.1`；`passthrough_only` 上游严禁静默跨协议翻译、静默 `1h→5m` 重放或默认 20s 提前掐断，且聚合上游模型列表须保留每模型 `native_endpoints` 防止 Claude/Gemini 被误派至 `/v1/responses`。
10. **跨平台 SQLite URI、Vault 身份缓存、IP Ban 饱和与 Star-IR 编码器终态**：构造 `file:` SQLite DSN 必须设 `OmitHost: true`（避免 Windows 盘符 `file://C:/` 与相对路径触发 `invalid uri authority`）；Vault 内存缓存须校验 `os.SameFile` + 反 symlink，首次建库须在 `vault.lock` 下二次查验防止并发覆写钥匙串主密钥；`IPBanTracker` 满载后须通过共享溢出桶在 `IsBanned` 侧 Fail-Closed 拦断未追踪 IP 暴力猜测，且仅在非封禁条目达批量门槛时驱逐以防 4095+2 交替绕过；全部 4 个 IR 流式编码器收到 `EventDone`/`EventError` 后必须短路忽略尾随事件，并行工具块须在 `finish()` 统一刷出避免交错文本丢参；Google Gemini HTTP 429 `RESOURCE_EXHAUSTED` 报错常含 `"billing"` 字样，不得覆盖 `KindRateLimit` 误触发全 Key 账单冷却。
11. **出站连接隔离、可选 uTLS 与代理头卫生（对照 `magpie` / `CPA`）**：多 Key 账号必须经 `OutboundClientPool.ClientForProfile` 按 `(proxy_url, provider/key, tls_fingerprint)` 隔离独立传输层严禁跨账号复用 TCP/TLS/HTTP2 连接（热重载调用 `Reset()`；可选 `uTLS` 指纹必须走白名单 Fail-Closed、严格校验证书严禁 `InsecureSkipVerify`、WS 升级裁减 ALPN 为 `http/1.1`、保留代理隧道与非截断式 `ResponseHeaderTimeout`）；转发上游前同时剥离 `Via`/`Cdn-Loop`/`Tailscale-*`/`X-Client-IP`/`X-Original-Forwarded-For`/`X-Cluster-Client-IP`/`Fastly-Client-IP`/`Fly-Client-IP`/`X-Azure-ClientIP`/`X-Arr-Log-Id`/`X-Hc-*`/`X-Envoy-*`/`X-Proxy-*`/`X-Vercel-*`/`X-Fly-*`/`X-Railway-*`/`X-Render-*`/`X-Nginx-*`/`X-Tea-*`/`Sec-*` 防止上游与本地 `magpie` 误判 `proxied`/`elsewhere`；严禁伪造 `Accept-Encoding: identity`（应删掉让 Go 自动发标准 `gzip` 并透明解压），入站同时支持有界 `gzip`/`x-gzip` 与 `zstd` 解压；Anthropic 上游仅替换纯通配 `Accept: */*` 并在非 `passthrough_only` 时剥离 `oauth-*` beta。
12. **硬隔离冷却、`noProbe` 禁穿透与 WS/SSE 内联错误闭环**：`TOS_VIOLATION`/停权/封禁进入 24h `KindDisabled` 硬隔离，且 `KindDisabled`、`KindAuthBilling`（含风控拒流/认证/账单）、`cloudflare_waf` 与显式长窗限流（`NoClientRetry=true`）均设 `noProbe` 禁止 `router` 兜底探测（全拦时零上游命中并回传 `X-Should-Retry: false` + 精确 `Retry-After`，且 `/v1/models` 刷新跳过硬隔离账号）；529 过载使用 30s→10m 退避+随机抖动；风控拒流/AUP 拒绝/Cloudflare WAF/上游 `X-Should-Retry: false` 须经 `SkipSameProvider` 阻断同厂商兄弟账号扩散；活跃冷却、硬隔离与 `no_probe` 须经 `0600` `cooldowns.json` 跨重启持久化；WebSocket 终态 `error`/`response.failed` 帧（每轮独立 `ExecutionSeq`，仅抽取 `response.error`/`error` 子对象，绝不扫描指令/模型输出正文或误冷却正常 `response.incomplete`）与已提交 SSE/HTTP 200 内联错误载荷（含紧接 TCP 断连）均须接入 `ClassifyHTTPFailure` 与冷却闭环（且不得覆写 `context_overflow`/`content_refusal`/`client_error` 等非冷却结论）。
13. **防封默认、本地限流与 5h/24h 软上限不污染冷却**：订阅型 Coding Plan 预设（`kimi-code`/`zhipu-coding`/`ark-coding`）开箱默认 `max_concurrency: 2`、`accounts_at_once: 1`、`min_interval_ms: 300`，且 `tea-ai provider add` 对本地聚合代理自动启用 `passthrough_only: true`；上游账号级 5h/24h 软上限（`max_5h_requests`/`max_rpd`/`max_day_tokens`，默认 0 关闭，SQLite 冷加载恢复且 Fail-Closed，覆盖 HTTP 与 WS Turn 1/2+）与本地 `max_concurrency`/`max_rpm`/`min_interval_ms`（带随机微抖动）/`accounts_at_once` 限流在拦截返回 429 `upstream_quota_guard`/`upstream_capacity_limit` 时绝不可污染上游失败冷却，且租约与预占释放须置于 `defer` 防止 `http.ErrAbortHandler` 泄漏槽位。
14. **WebSocket 停机排空、Token 计数旁路与隐式缓存粘性**：`/v1/responses` 原生 WebSocket 透传须在 `CloseEvents()`/`Close()` 中取消上下文并等待 `wsWG` 排空（避免 `httpSrv.Shutdown` 忽略劫持连接引发 goroutine 泄漏或关库竞态）；`/messages/count_tokens` 与 `:countTokens` 仅走主选单候选、不占限流/软上限且不污染生成冷却；`affinity.mode: auto` 须对显式会话 ID 与 `>=1024` 输入隐式缓存首轮保粘性防止 OpenAI/Codex/Gemini/Coding Plan 第 2 轮跨账号弹跳。
15. **滚动日志单写者、全类型脱敏与 SQLite 跨进程并发一致性**：持久化 `daemon.log` `RollingLogFile` 仅允许在获取 `daemon.lock` 后由 `StartManaged` 唯一打开并在 `onShutdown` 末步关闭（轮转前先对主路径与 `.1..N` 备份路径做反 symlink 预检，锁前失败除 `ErrAlreadyRunning` 与顶层 panic 仅走一次性 `AppendPrivateLogLine` 写完即关），防止并发 `EnsureDetached` 败方或双句柄破坏 Windows `MoveFileEx` 轮转与 Unix inode；`NewRedactedLogger` 必须覆盖 `KindLogValuer`（带递归深度上限）与全部 `KindAny`（含 `[]byte`/struct/`error`）；`EventHub.Publish` 须在释放 `h.mu` 后再调用日志回调，且 `X-Request-Id` 中间件严禁包装 `http.ResponseWriter`；SQLite `PRAGMA user_version` 迁移（`v2` 零写锁快退、高版本透传 `ExitUsage` Fail-Closed）与 `PruneUsage` 必须使用显式 `BEGIN IMMEDIATE`（避免 WAL 跨进程 `BEGIN DEFERRED` 读升写直接报 `SQLITE_BUSY_SNAPSHOT` 绕过 `busy_timeout`），`KeyWindowTotals` 须以单条 SQL 内联 `client_keys.archived_{tokens,usd}` 消除并发清理时的快照撕裂。

## 本仓库强制审查 Pass

除通用正确性与测试质量外，审查本仓库任何代码变更必须执行以下 pass：

1. **契约与分层门禁**：确认 `tea-guard check --all --format agent`（以及存在 `.tea-guard/tests/` 时的 `tea-guard test --format agent`）退出码 `0`（无未说明的忽略或降级），且 `go list -f '{{.ImportPath}}: {{.Imports}}' ./internal/... ./cmd/...` 符合 [CONTRACT.md](./CONTRACT.md) 的 5 层单向依赖与无环规则；若改动触及架构边界、原语或持久化格式，确认 `CONTRACT.md` 已在同一次改动中同步更新。
2. **密钥、脱敏与鉴权边界**：确认没有任何路径将明文 API Key、客户端 Secret 或随机生成的 bearer token 写入 `config.yaml`、日志、stdout、stderr、子进程 `argv` 或错误响应；确认代理转发上游前无条件剥离客户端入站鉴权头（`Authorization`、`x-api-key`、`x-goog-api-key`）及入站 query `key`；确认 OS Keychain 不可用或双密文库冲突时不发生静默明文回退；确认空/免鉴权自定义 Provider 不会按协议类型跨厂商回退读取其他内置环境变量；确认鉴权比较使用恒定时间比对。
3. **零 CGO、跨平台编译、扩展与并发安全**：确认 `CGO_ENABLED=0 go build ./cmd/tea-ai`、`GOOS=linux`/`GOOS=windows` 零 CGO 交叉编译（含测试编译）、`go vet ./...`、`golangci-lint run ./...`（含 `bodyclose`/`exhaustive`）、`go test -race -count=1 ./...`、`make test-ext`（Node.js 扩展与 5 平台 npm 打包测试）及 `make fuzz-smoke`（8 组 Fuzz 烟测，可统一通过 `make ci` 运行）全部通过；核查 HTTP/守护进程集成测试包含 goroutine 泄漏断言，流式请求取消、上游超时与停机路径无 goroutine/body/文件锁泄漏，入站请求体与流/行读取有明确上限且服务端不设切断长 SSE 的全局 `WriteTimeout`。
4. **流式透传与协议保真**：确认原生直通路径不破坏客户端未知字段与 `cache_control`，正确处理压缩编码与 hop-by-hop/`Content-Length` 头，上游错误状态码与 SSE 帧完整透传，旁路用量解析异常绝不中断响应流，且针对顶层 `"model"` 字节改写、SSE 分包切分与脱敏具备差分 Fuzz 与对抗性 1-byte 分片测试。
5. **跨平台对称与开源卫生**：涉及文件权限、文件锁、原子替换、子进程脱离与系统钥匙串代码时，核查 `unix` 与 `windows` 构建标签对称性；确认 `gitleaks` 零告警且无个人本地路径、私人主机名或硬编码凭据。

## 仓库级严重级校准（与通用 P0/P1/P2 的差异）

- **P0（阻断）**：任何形式的明文密钥/token 泄漏（含打印至 stderr/日志/错误体、`argv` 暴露、转发泄漏入站网关 token 给上游或跨 Provider 串 Key）；静默明文密钥库回退；未经显式配置与鉴权的非 loopback 暴露；流式响应静默截断、吞错或因旁路统计崩溃中断主响应；引入 CGO 依赖或导致构建/`-race` 测试失败。
- **P1（必须修复）**：违反 [CONTRACT.md](./CONTRACT.md) 分层方向或绕过已登记唯一原语；新增/修改架构原语却未同步更新 `CONTRACT.md`；goroutine/连接/文件描述符/锁泄漏；无界读取上游或客户端 body/SSE 行；配置文件持久化意外带入进程临时环境变量。
- **P2（建议改进）**：新文件或函数超出 `400/60` 行警告线（强制线 `600/80` 行、圈复杂度 `15`）、边缘单测缺口或局部命名/注释澄清。

## 跳过路径

- 只读内嵌第三方模型元数据快照（[internal/catalog/data/models_snapshot.json](./internal/catalog/data/models_snapshot.json)）与机器生成的依赖锁文件（如 `go.sum`）免做常规代码风格与文件行数审查，但仍须核查数据来源、格式合法性与开源许可证归属。
