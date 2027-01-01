# Changelog

All notable changes to `tea-ai` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Zero-CGO Pure-Go Single Binary**: Static cross-compilation (`CGO_ENABLED=0`) for macOS (`arm64`/`amd64`), Linux (`amd64`/`arm64`), and Windows (`amd64`).
- **Four-Protocol Native Passthrough & Center Star-IR Translation**:
  - OpenAI Chat Completions (`/v1/chat/completions`), OpenAI Responses (`POST /v1/responses` and native WebSocket `GET /v1/responses` with `zstd` inbound compression), Anthropic Messages (`/v1/messages`, `/v1/messages/count_tokens`), and Gemini (`/v1beta/models/...`).
  - Zero-overhead same-protocol byte passthrough preserving unknown fields and `cache_control`, plus zero-dependency Star-IR bidirectional streaming/non-streaming translation (`internal/protocol/ir`) with thinking pipelines, reversible `tea_tid_v1_` tool IDs, and Anthropic `1h -> 5m` cache downgrade retry.
- **Multi-Key Pooling, Routing & Anti-Ban Protection**:
  - Seven route-group strategies (`order`, `rotate`, `weight`, `usage`, `cheapest`, `fastest`, `drain`), prompt-cache affinity (`affinity.json`), dual-layer `ExecutionSeq` persistent cooldowns (`cooldowns.json`), and non-aborting two-stage `HoldWriter` slow-thinking timeouts.
  - Per-key isolated HTTP/TLS transport pools with optional pure-Go uTLS fingerprinting, `max_concurrency`/`max_rpm`/`min_interval_ms` with jitter, `accounts_at_once` FIFO egress pacing, optional 5h/24h soft quota guards, out-of-the-box Coding Plan presets, and local aggregator proxy auto-detection (including local `magpie` port `3425` enabling `passthrough_only: true`).
- **Zero-Plaintext Secret Management & Two-Plane Security**:
  - Declarative YAML config (`KnownFields(true)`, comment-preserving atomic writes, hot reload, base-URL validation rejecting trailing protocol action paths), strict `KeyRef` allowlist (`vault:<id>`, `${ENV_VAR}`, `none`), OS Keychain + XChaCha20-Poly1305 encrypted vault (with explicit Argon2id `encrypted-file` mode for headless environments), and `tea-ai vault <status|set|list|remove>` CLI management.
  - Loopback-by-default binding, dedicated local control channel isolation when `server.allow_remote: true`, `server.management_secret` strength checks, Safe Mode, 5-failure/30m IP Ban with overflow bucket, and strict `/_internal/*` vs `/v1/*` plane isolation.
- **SQLite WAL Ledger, Schema Migrations & Budget-Safe Retention**:
  - Zero-CGO `modernc.org/sqlite` async batched usage ledger, SHA-256 hashed `tea_sk_*` multi-tenant keys with fail-closed atomic budgets, `PRAGMA user_version` migrations (`v0 -> v2`, fail-closed on newer schemas), and 90-day default retention cleanup (`server.usage_retention_days`, `0` to disable, `>= 35` days minimum) that atomically archives client lifetime totals into `client_keys` before deleting old rows.
- **Redacted Rotating Diagnostics & CLI Operations**:
  - Single-writer `0600` rotating JSONL `$TEA_AI_HOME/daemon.log` with full-kind secret redaction, server-generated `X-Request-Id` correlation headers, auto-reload error logging, IP ban warnings, uniform `-h`/`--help` across all commands and subcommands, onboarding diagnostics (`tea-ai doctor` unset env warnings, `tea-ai models` empty-provider hints, loopback `401` key hint), `tea-ai daemon logs [--lines N] [--follow] [--json]`, `tea-ai usage prune [--older-than <N>d] [--dry-run] [--json]`, embedded zero-CDN Web UI (`/ui/`), and live terminal dashboard (`tea-ai top`).
- **`@futuretea/tea` Native Integration & 5-Platform Release Pipeline**:
  - Zero-dependency TypeScript extension (`integrations/tea/`), agent skill (`skills/tea-ai/SKILL.md`), 5-platform npm packaging (`scripts/stage-npm-packages.mjs`), macOS + Linux CI, and Tag-triggered GitHub Release / conditional npm publish workflow.

### Known Limitations

- Windows private directory/file hardening currently enforces reparse-point checks and `MoveFileEx` atomic replacement; Windows owner DACL tightening is deferred to a subsequent release.
- `tea-ai usage --range all` reports detail rows within the configured retention window while client key lifetime budget enforcement (`total_tokens` / `total_usd`) remains exact via archived totals in `client_keys`.
