# Security Policy / 安全策略

## Supported Versions / 支持版本

安全修复面向当前 `main` 分支与最新发布的 `0.x` 版本提供。

Security fixes are provided for the current `main` branch and the latest `0.x` release.

## Reporting a Vulnerability / 漏洞报告

**请勿通过公开 GitHub Issue 报告安全漏洞。**  
**Please do not report security vulnerabilities through public GitHub issues.**

请通过 GitHub Security Advisories 私密提交报告：

- https://github.com/futuretea/tea-ai/security/advisories/new

报告中建议包含：

- 漏洞类型与影响范围（如密钥泄漏、鉴权绕过、SSRF/重定向绕过、跨租户越权、流式错误泄露等）
- 最小复现步骤、触发配置（脱敏，切勿包含真实 API Key 或生产凭据）与受影响版本
- 如有修复建议或缓解措施可一并附上

我们会在收到报告后尽快确认受理，并与报告者协调修复及披露节奏。

## Security Model Highlights / 安全边界概览

`tea-ai` 默认遵循以下安全不变量（详见 [CONTRACT.md](./CONTRACT.md) 与 [README.md](./README.md)）：

- **本机优先**：默认仅监听 loopback（`127.0.0.1` / `[::1]`），开放远端共享必须显式设置 `server.allow_remote: true`。
- **零明文密钥落盘**：禁止在 `config.yaml`、`models.json`、CLI 参数或日志中保存明文 API Key 与 bearer token。
- **双平面隔离**：控制面（`/_internal/*`）仅接受本机控制通道 token 或强 `server.management_secret`，与客户端推理/观测面（`/v1/*`、`tea_sk_*`）严格隔离。
- **Fail-Closed**：Vault 不可用、主密钥丢失、反代配置错误、预算超限或未知角色均默认拒绝，绝不静默降级为明文或放行。
