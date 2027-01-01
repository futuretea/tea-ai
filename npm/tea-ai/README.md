# `@futuretea/tea-ai`

Lightweight, zero-CGO single-binary LLM API gateway (OpenAI Chat / Responses, Anthropic Messages, Gemini) with an optional zero-dependency `@futuretea/tea` extension.

## Installation

Requires **Node.js >= 22.18.0**.

```bash
npm install -g @futuretea/tea-ai
```

Prebuilt static binaries are distributed via platform `optionalDependencies` for:

- `darwin-arm64` (`@futuretea/tea-ai-darwin-arm64`)
- `darwin-x64` (`@futuretea/tea-ai-darwin-x64`)
- `linux-x64-gnu` (`@futuretea/tea-ai-linux-x64-gnu`)
- `linux-arm64-gnu` (`@futuretea/tea-ai-linux-arm64-gnu`)
- `win32-x64-msvc` (`@futuretea/tea-ai-win32-x64-msvc`)

Override the executable path at runtime with `TEA_AI_BIN`.

## Quick Start

```bash
tea-ai init
tea-ai provider add deepseek          # prompts hidden API key into encrypted vault
tea-ai daemon start
tea-ai key create my-app              # mints a tea_sk_* key (shown once)
```

Point any OpenAI-compatible SDK (`baseURL: "http://127.0.0.1:3435/v1"`), Anthropic SDK (`baseURL: "http://127.0.0.1:3435"`), or Gemini client (`http://127.0.0.1:3435` for official SDKs, or `http://127.0.0.1:3435/v1beta` for versioned-base clients) at the gateway with your `tea_sk_*` key and model `<provider>/<model>` (e.g. `deepseek/deepseek-chat`).

On headless Linux servers/containers without an OS keychain, use `--api-key-env <ENV_NAME>` or set `TEA_AI_CREDENTIAL_STORE=encrypted-file` with a `0600` `TEA_AI_VAULT_PASSPHRASE_FILE`. Run `tea-ai <command> --help` for full CLI flags, or see the [full documentation](https://github.com/futuretea/tea-ai#readme).

## Optional `@futuretea/tea` Extension Hook

The JS export is an optional extension hook for the `@futuretea/tea` coding agent host (not a general-purpose Node.js LLM SDK):

```ts
import { registerTeaAIExtension } from "@futuretea/tea-ai";

registerTeaAIExtension(pi);
```
