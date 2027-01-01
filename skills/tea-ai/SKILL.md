---
name: tea-ai
description: Use tea-ai as a lightweight, zero-CGO LLM API gateway natively integrated with @futuretea/tea (setup, providers, multi-key pools, route groups, client keys, usage ledger, remote sharing, and diagnostics).
---

# tea-ai Agent Skill

Guide AI coding agents to set up, configure, monitor, and troubleshoot `tea-ai` — a pure-Go, zero-CGO single-binary LLM API gateway supporting OpenAI Chat, OpenAI Responses, Anthropic Messages, and Gemini with native fast-path passthrough, center Star-IR cross-protocol translation, multi-key route groups, SQLite WAL usage/budget tracking, and native `@futuretea/tea` integration.

## Core Rules

1. **Zero plaintext secrets anywhere**: Never write raw API keys, client secrets (`tea_sk_*`), or bearer tokens into `config.yaml`, `models.json`, logs, stdout, stderr, or CLI flags (`argv`). Always store credentials via `tea-ai provider add <id> --api-key-stdin`, `tea-ai vault set <id> --stdin` (`vault:<id>`), or `${ENV_VAR}` references (with `--api-key-env <ENV_NAME>`, always pass the bare variable name without `$`).
2. **Diagnose read-only before mutating**: Run `tea-ai doctor --json`, `tea-ai daemon status --json`, and `tea-ai daemon logs --lines 50 --json` (all strictly read-only and never acquire `daemon.lock`) before modifying `config.yaml`, resetting cooldowns, or restarting the daemon.
3. **Preserve loopback-by-default and two-plane security**: Keep `server.listen` on `127.0.0.1` / `[::1]` unless the user explicitly opts into remote sharing (`server.allow_remote: true`). For remote mode, always configure `server.management_secret` (`>= 16` non-whitespace characters, MUST NOT start with `tea_sk_`) via a dedicated server env var such as `${TEA_AI_SERVER_MANAGEMENT_SECRET}` or `vault:<id>` — **never** reference the client-side `${TEA_AI_MANAGEMENT_SECRET}` in `config.yaml` because `tea-ai daemon start` scrubs it when spawning detached daemons. Enforce strict two-plane separation: `management_secret` is for `/_internal/*` only (never `/v1/*`), while `tea_sk_*` client keys (including `--role admin`) grant `/v1/*` observability + inference ONLY and **never** `/_internal/*` management/config access. Prefer revocable `--role readonly` keys for routine monitoring dashboards, and keep `server.safe_mode: true` unless remote management writes are explicitly required.
4. **Stay within standard API boundaries**: `tea-ai` serves standard API keys, Coding Plans, compatible relays, and local endpoints (such as Ollama). Do not suggest OAuth/CLI subscription reverse-engineering workarounds or external plugin runtimes.

## Workflows

### 1. Detect Installation & First-Time Setup

1. Check locally without network access: `command -v tea-ai`.
2. If not installed, present installation options:
   - npm (requires Node.js >= 22.18.0; `darwin-arm64`, `darwin-x64`, `linux-x64-gnu`, `linux-arm64-gnu`, `win32-x64-msvc` prebuilt zero-CGO binaries + `@futuretea/tea` extension): `npm install -g @futuretea/tea-ai`
   - Go source (`Go 1.26+`, zero CGO): `CGO_ENABLED=0 go install github.com/futuretea/tea-ai/cmd/tea-ai@latest`
3. Initialize declarative YAML config (`~/.tea-ai/config.yaml`), inspect presets, and add providers via stdin when the env var already exists (never substitute a raw key literal into `printf` or `argv`; if no env var is set, ask the user to run interactive `tea-ai provider add <id>` in their own terminal):
   ```bash
   tea-ai init --json
   tea-ai provider presets --json
   printf '%s\n' "$DEEPSEEK_API_KEY" | tea-ai provider add deepseek --api-key-stdin --json
   # For headless Linux / containers without an OS keychain, set:
   #   TEA_AI_CREDENTIAL_STORE=encrypted-file
   #   TEA_AI_VAULT_PASSPHRASE_FILE=/path/to/0600-passphrase-file
   # Use `tea-ai vault set server/management --stdin` to store custom vault:<id> secrets
   # (such as server.management_secret), and `tea-ai vault status --json` to inspect backend state.
   # Coding Plan presets (kimi-code / zhipu-coding / ark-coding) apply safe out-of-the-box limits
   # (max_concurrency=2, accounts_at_once=1, min_interval_ms=300), and local aggregator proxies
   # auto-enable passthrough_only: true unless --passthrough-only=false is explicitly passed.
   # Custom endpoint URLs (--chat-url / --responses-url / --anthropic-url) take base URLs only
   # (e.g. https://relay.example.com/v1), NOT full action paths (/chat/completions, /responses, /messages).
   tea-ai provider test deepseek --json
   tea-ai daemon start --json
   tea-ai doctor --json
   ```

### 2. Multi-Key Pooling, Route Groups & Hot Reload

Add multiple keys under a provider, assemble a route group (`order|rotate|weight|usage|cheapest|fastest|drain`), and reload live without dropping active streams:

```bash
printf '%s\n' "$BACKUP_KEY" | tea-ai provider key add deepseek backup --api-key-stdin --weight 2 --json
tea-ai group add coding --strategy rotate \
  --member deepseek/deepseek-chat#default \
  --member deepseek/deepseek-chat#backup --json
tea-ai daemon reload --json
tea-ai cooldown reset --json
```

### 3. Client API Keys, Budgets & Usage Inspection

Mint scoped `tea_sk_*` keys (only SHA-256 hashes are stored in `0600` `usage.db`; raw keys are shown once). Roles are strictly `/v1/*`-only (`user`: scoped inference + self `/v1/tea-ai/{usage,me}`; `readonly`: global read-only observability, no inference; `admin`: global read-only observability + inference ONLY, **never** `/_internal/*` management/config access):

```bash
tea-ai key create teammate --role user \
  --allow-model "group/*" --alias "fast=group/coding" \
  --max-concurrency 3 --day-tokens 200000 --day-usd 5.0 --json
tea-ai key list --json
tea-ai key limit <key_id> --day-usd 10.0 --json
tea-ai usage --range 24h --json
tea-ai usage --range 7d --key <key_id> --json
tea-ai usage prune --older-than 90d --dry-run --json
tea-ai key revoke <key_id> --json
```

### 4. Using `tea-ai` Inside `@futuretea/tea`

When the `@futuretea/tea-ai` extension is loaded in `@futuretea/tea`:
- Use `/ai status`, `/ai models`, `/ai sync`, `/ai reload`, `/ai cooldown reset`, `/ai usage 24h`, `/ai me`, and `/ai footer compact|full|off`.
- For scoped `user`-role `tea_sk_*` keys, `/ai` and `/ai status` automatically fall back to `/v1/tea-ai/me` on HTTP 403 (and the footer caches 403 per credential so subsequent polls query `/v1/tea-ai/me` directly).
- For remote gateways, run `/login tea-ai` to store `tea_sk_*` credentials in `0600` `auth.json` (never written into `models.json`). Remote `/ai reload` and `/ai cooldown reset` require the client-side `TEA_AI_MANAGEMENT_SECRET` env var — inject only on demand for maintenance, never keep it permanently exported in coding-agent shells (see Core Rule 3 for server-side config separation).
- Models route directly to their native gateway endpoint (`/v1/responses`, `/v1/messages`, `/v1/chat/completions`, or `/v1beta/models`) with exact decimal pricing and `tea/<id>` virtual-route footer support.

## Anti-Patterns

| Anti-Pattern | What to Do Instead |
|---|---|
| Passing API keys on the command line, passing `--api-key-env $VAR` with `$`, or pasting secrets into `config.yaml` | Use `--api-key-stdin` (`vault:<id>`), `tea-ai vault set <id> --stdin`, or `--api-key-env VAR_NAME` (bare variable name without `$`) |
| Passing full action paths (`/chat/completions`, `/responses`, `/messages`) to `--chat-url` / `--responses-url` / `--anthropic-url` | Pass only the base URL (e.g. `https://relay.example.com/v1`); `tea-ai` appends protocol action paths automatically |
| Binding `0.0.0.0` without `allow_remote: true` and scoped `tea_sk_*` keys | Keep `127.0.0.1:3435` locally, or configure `allow_remote: true`, `management_secret` (`>= 16` chars, non-`tea_sk_`), and `tea-ai key create` |
| Referencing `${TEA_AI_MANAGEMENT_SECRET}` in `config.yaml` or exporting it permanently in coding-agent shells | Follow Core Rule 3: use a distinct server var (`${TEA_AI_SERVER_MANAGEMENT_SECRET}`) or `vault:<id>` in `config.yaml`, and inject `TEA_AI_MANAGEMENT_SECRET` only on demand |
| Expecting `tea_sk_* --role admin` to access `/_internal/*` or sharing `management_secret` for routine read-only dashboards | Follow Core Rule 3: keep `/_internal/*` (`management_secret`) and `/v1/*` (prefer `--role readonly` keys for monitoring) strictly separate |
| Restarting the daemon manually after routine `config.yaml` edits | Rely on automatic hot-reload or run `tea-ai daemon reload --json` (use `tea-ai daemon restart` only when changing `server.listen`, `server.allow_remote`, or process env vars) |
| Writing bearer tokens into `@futuretea/tea`'s `models.json` | Let the extension resolve tokens dynamically from `0600` `daemon.json` or `0600` `auth.json` |
