> **消费协议**：改代码前，从仓库根到当前包逐层读 `REVIEW.md`（近的覆盖远的）；设计敏感改动或触及架构/原语边界前，再逐层读 `CONTRACT.md`（先核对既有原语与唯一闸口，不得绕过）。Review 时按下方强制审查 pass 与仓库级严重级校准逐项核对，并对照 `CONTRACT.md` 查边界漂移与原语绕过。

# `tea-ai` 代码审查契约

**典型失败形态**：上游/客户端密钥泄漏或静默明文落盘、流式代理热路径静默截断或错误传播失真、破坏零 CGO 单二进制构建或绕过单向模块分层边界。

## 付过代价的坑

> 本仓库处于 Bootstrap 初始态，尚未产生历史故障或返工记录。后续仅收录在真实开发、测试或审查中付过代价的缺陷模式与必守写法，不收录假设性威胁。

## 本仓库强制审查 Pass

除通用正确性与测试质量外，审查本仓库任何代码变更必须执行以下 pass：

1. **契约与分层门禁**：确认 `tea-guard check --all --format agent`（以及存在 `.tea-guard/tests/` 时的 `tea-guard test --format agent`）退出码 `0`（无未说明的忽略或降级），且 `go list -f '{{.ImportPath}}: {{.Imports}}' ./internal/... ./cmd/...` 符合 [CONTRACT.md](./CONTRACT.md) 的 5 层单向依赖与无环规则；若改动触及架构边界、原语或持久化格式，确认 `CONTRACT.md` 已在同一次改动中同步更新。
2. **密钥、脱敏与鉴权边界**：确认没有任何路径将明文 API Key、客户端 Secret 或随机生成的 bearer token 写入 `config.yaml`、日志、stdout、stderr、子进程 `argv` 或错误响应；确认代理转发上游前无条件剥离客户端入站鉴权头（`Authorization`、`x-api-key`、`x-goog-api-key`）及入站 query `key`；确认 OS Keychain 不可用或双密文库冲突时不发生静默明文回退；确认空/免鉴权自定义 Provider 不会按协议类型跨厂商回退读取其他内置环境变量；确认鉴权比较使用恒定时间比对。
3. **零 CGO、跨平台编译与并发安全**：确认 `CGO_ENABLED=0 go build ./cmd/tea-ai`、`GOOS=linux`/`GOOS=windows` 零 CGO 交叉编译（含测试编译）、`go vet ./...`、`golangci-lint run ./...`（含 `bodyclose`/`exhaustive`）、`go test -race -count=1 ./...` 全部通过；核查 HTTP/守护进程集成测试包含 goroutine 泄漏断言，流式请求取消、上游超时与停机路径无 goroutine/body/文件锁泄漏，入站请求体与流/行读取有明确上限且服务端不设切断长 SSE 的全局 `WriteTimeout`。
4. **流式透传与协议保真**：确认原生直通路径不破坏客户端未知字段与 `cache_control`，正确处理压缩编码与 hop-by-hop/`Content-Length` 头，上游错误状态码与 SSE 帧完整透传，旁路用量解析异常绝不中断响应流，且针对顶层 `"model"` 字节改写、SSE 分包切分与脱敏具备差分 Fuzz 与对抗性 1-byte 分片测试。
5. **跨平台对称与开源卫生**：涉及文件权限、文件锁、原子替换、子进程脱离与系统钥匙串代码时，核查 `unix` 与 `windows` 构建标签对称性；确认 `gitleaks` 零告警且无个人本地路径、私人主机名或硬编码凭据。

## 仓库级严重级校准（与通用 P0/P1/P2 的差异）

- **P0（阻断）**：任何形式的明文密钥/token 泄漏（含打印至 stderr/日志/错误体、`argv` 暴露、转发泄漏入站网关 token 给上游或跨 Provider 串 Key）；静默明文密钥库回退；未经显式配置与鉴权的非 loopback 暴露；流式响应静默截断、吞错或因旁路统计崩溃中断主响应；引入 CGO 依赖或导致构建/`-race` 测试失败。
- **P1（必须修复）**：违反 [CONTRACT.md](./CONTRACT.md) 分层方向或绕过已登记唯一原语；新增/修改架构原语却未同步更新 `CONTRACT.md`；goroutine/连接/文件描述符/锁泄漏；无界读取上游或客户端 body/SSE 行；配置文件持久化意外带入进程临时环境变量。
- **P2（建议改进）**：新文件或函数超出 `400/60` 行警告线（强制线 `600/80` 行、圈复杂度 `15`）、边缘单测缺口或局部命名/注释澄清。

## 跳过路径

- 后续引入的只读内嵌第三方模型元数据快照（如 `models.dev` 静态数据文件）与机器生成的 lockfile 免做常规代码风格与文件行数审查，但仍须核查数据来源、格式合法性与开源许可证归属。
