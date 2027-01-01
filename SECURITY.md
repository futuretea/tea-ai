# Security Policy / 安全策略

## Supported Versions / 支持版本

安全修复面向当前 `main` 分支与最新发布的 `0.x` 版本提供。

Security fixes are provided for the current `main` branch and the latest `0.x` release.

## Reporting a Vulnerability / 漏洞报告

**请勿通过公开 GitHub Issue 报告安全漏洞。**  
**Please do not report security vulnerabilities through public GitHub issues.**

请通过 GitHub Security Advisories 私密提交报告 / Please report vulnerabilities privately via GitHub Security Advisories:

- https://github.com/futuretea/tea-ai/security/advisories/new

报告中建议包含 / Please include:

- 漏洞类型与影响范围（如密钥泄漏、鉴权绕过、SSRF/重定向绕过、跨租户越权、流式错误泄露等）  
  Vulnerability class and impact (e.g. secret leakage, auth bypass, SSRF/redirect bypass, cross-tenant privilege escalation, streaming error leakage)
- 最小复现步骤、触发配置（脱敏，切勿包含真实 API Key 或生产凭据）与受影响版本  
  Minimal reproduction steps, redacted configuration (never include real API keys or production credentials), and affected version
- 如有修复建议或缓解措施可一并附上  
  Suggested fix or mitigation, if available

我们目标在收到报告后 **72 小时内**确认受理，并与报告者协调修复及披露节奏。第三方上游厂商、中转站或外部反向代理自身的安全问题不在本仓库负责范围内。  
We aim to acknowledge reports within **72 hours** and coordinate remediation and disclosure with the reporter. Security issues in third-party upstream providers, relays, or external reverse proxies are out of scope for this repository.

## Security Model Highlights / 安全边界概览

`tea-ai` 默认遵循以下安全不变量（详见 [CONTRACT.md](./CONTRACT.md) 与 [README.md](./README.md)）：  
`tea-ai` enforces the following security invariants by default (see [CONTRACT.md](./CONTRACT.md) and [README.md](./README.md)):

- **本机优先 / Loopback by Default**：默认仅监听 loopback（`127.0.0.1` / `[::1]`），开放远端共享必须显式设置 `server.allow_remote: true`。  
  Listens on loopback (`127.0.0.1` / `[::1]`) by default; remote sharing requires explicit `server.allow_remote: true`.
- **零明文密钥落盘 / Zero Plaintext Secrets at Rest**：禁止在 `config.yaml`、`models.json`、CLI 参数或日志中保存明文 API Key 与 bearer token。  
  Raw API keys and bearer tokens are forbidden in `config.yaml`, `models.json`, CLI arguments, and logs.
- **双平面隔离 / Two-Plane Isolation**：控制面（`/_internal/*`）仅接受本机控制通道 token 或强 `server.management_secret`，与客户端推理/观测面（`/v1/*`、`tea_sk_*`）严格隔离。  
  The control plane (`/_internal/*`) accepts only the local control-channel token or a strong `server.management_secret`, strictly isolated from `/v1/*` client keys (`tea_sk_*`).
- **Fail-Closed**：Vault 不可用、主密钥丢失、反代配置错误、预算超限或未知角色均默认拒绝，绝不静默降级为明文或放行。  
  Unavailable vault, missing master key, invalid trusted-proxy config, exceeded budgets, or unknown roles always fail closed without silent plaintext fallback or bypass.
