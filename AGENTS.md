# 仓库开发指引（`tea-ai`）

## Repo Contract

本仓库采用 `CONTRACT.md` / `REVIEW.md` 规范性契约：改代码前，从仓库根到当前包逐层读 `REVIEW.md`（近的覆盖远的，命中的 skill 接线按强制引用加载）；设计敏感改动或触及原语边界前再逐层读 `CONTRACT.md`（先看既有原语与唯一闸口，不得绕过）；改变架构边界或原语必须在同一次改动内更新受影响的 `CONTRACT.md`（维护约定见 `repo-contract` skill）。
review 时同样从仓库根逐层读 `REVIEW.md`（审查 pass 与严重级校准即本仓库 review 标准），涉及边界/原语时对照 `CONTRACT.md`。

## 技术基线与开发约定

- **语言与构建**：纯 Go（`go 1.26+`），强制零 CGO（`CGO_ENABLED=0`），产出跨平台静态单二进制。
- **配置格式**：声明式 YAML（默认 `$TEA_AI_HOME/config.yaml` 或 `~/.tea-ai/config.yaml`），严禁将明文 API Key、token 或密码写入配置文件。
- **边界定位**：仅面向标准 API Key 与兼容端点（主流厂商、Coding Plan、中转站、本地模型及多 Key 池化）；不内置第三方订阅 OAuth/CLI 逆向、不引入外部 JS/Bun 插件运行时、不改写第三方 Agent 配置文件。
- **与 `@futuretea/tea` 集成**：后续 `integrations/tea/` 保持零 npm 运行时依赖（仅使用 Node.js 内置模块）、严禁 `shell: true`、严禁在 `before_agent_start` 中改写 `systemPrompt`。

## 验证命令

提交或交付任何代码变更前，运行适用的全部检查（Bootstrap 纯文档阶段以 `tea-guard check` 与 `gitleaks` 为准，Go 源码及 `.tea-guard/tests/` 落地后执行完整集合，或直接运行 `make ci`）：

- `go vet ./...`
- `go test -race -count=1 ./...`
- `CGO_ENABLED=0 go build ./cmd/tea-ai`
- `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -exec true -run=^$ ./...` 与 `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go test -exec true -run=^$ ./...`（零成本交叉编译全部源码与测试，消除 macOS 跨平台盲区）
- `golangci-lint run ./...`（若已安装，重点覆盖 `bodyclose`、`exhaustive`、`staticcheck`、`errcheck`）
- `tea-guard check --all --format agent`（若已安装）
- `tea-guard test --format agent`（存在 `.tea-guard/tests/` 夹具且已安装 `tea-guard` 时必跑）
- `gitleaks detect --source . --no-git`（若已安装）

## 开源与安全卫生

- 禁止在受版本控制的文件、测试、文档或日志中写入真实 API Key、token、私人域名、内网主机名或个人本地绝对路径。
