/**
 * Local daemon discovery, on-demand spawn/version-upgrade, and bounded HTTP
 * client for the @futuretea/tea tea-ai extension (Node.js built-ins only).
 */

import { execFile } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { hasUnsafeControlChars, isPlainObject, sanitizeInline } from "./fs-atomic.ts";

export const PROVIDER_ID = "tea-ai" as const;
export const PROVIDER_NAME = "tea-ai" as const;
export const ROOT_ENV = "TEA_AI_URL" as const;
export const API_KEY_ENV = "TEA_AI_API_KEY" as const;
export const STORED_MARKER_ENV = "TEA_AI_AUTH_STORED" as const;
export const BIN_ENV = "TEA_AI_BIN" as const;
export const HOME_ENV = "TEA_AI_HOME" as const;
export const DEFAULT_GATEWAY_ROOT = "http://127.0.0.1:3435" as const;

export const HTTP_TIMEOUT_MS = 8_000;
export const SPAWN_TIMEOUT_MS = 12_000;
export const UPGRADE_RESTART_TIMEOUT_MS = 25_000;
export const MAX_HTTP_RESPONSE_BYTES = 4 * 1024 * 1024;
export const MAX_ERROR_BODY_BYTES = 8 * 1024;

const IPV4_LOOPBACK_RE = /^127(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3}$/;

export type FetchImpl = typeof fetch;

export interface DaemonMeta {
  readonly pid: number;
  readonly addr: string;
  readonly token: string;
  readonly version?: string;
}

export type ModelsJsonAuthMode =
  | { readonly kind: "local-daemon" }
  | { readonly kind: "env"; readonly envVar?: string }
  | { readonly kind: "stored-credential" };

export interface GatewayAuthContext {
  readonly root: string;
  readonly token: string;
  readonly local: boolean;
  readonly stored: boolean;
  readonly authMode: ModelsJsonAuthMode;
}

export interface GatewayRequestOptions {
  readonly signal?: AbortSignal;
  readonly timeoutMs?: number;
  readonly fetchImpl?: FetchImpl;
}

export interface DaemonRuntimeState {
  readonly homeDir: string;
  readonly env: NodeJS.ProcessEnv;
  readonly binPath: string;
  readonly expectedVersion: string;
  readonly autoRestartOnVersionMismatch: boolean;
  upgradeAttempted: boolean;
  upgradeInFlight: Promise<DaemonMeta | null> | null;
}

export interface TeaAIStatusPayload {
  readonly status?: string;
  readonly version?: string;
  readonly uptime_seconds?: number;
  readonly mode?: string;
  readonly safe_mode?: boolean;
  readonly providers_count?: number;
  readonly groups_count?: number;
  readonly cooldowns?: readonly unknown[];
  readonly in_flight?: readonly unknown[];
  readonly usage_24h?: {
    readonly requests?: number;
    readonly input_tokens?: number;
    readonly output_tokens?: number;
    readonly cost_usd?: number;
  };
}

export interface TeaAIUsagePayload {
  readonly range?: string;
  readonly summary?: {
    readonly requests?: number;
    readonly input_tokens?: number;
    readonly output_tokens?: number;
    readonly cost_usd?: number;
  };
  readonly by_model?: readonly {
    readonly provider?: string;
    readonly model?: string;
    readonly requests?: number;
    readonly cost_usd?: number;
  }[];
}

export interface TeaAIMePayload {
  readonly key_id?: string;
  readonly name?: string;
  readonly role?: string;
  readonly in_flight?: number;
  readonly limits?: { readonly day_tokens?: number; readonly day_usd?: number };
  readonly used?: {
    readonly day?: { readonly tokens?: number; readonly usd?: number };
    readonly total?: { readonly tokens?: number; readonly usd?: number };
  };
}

export function resolveHomeDir(env: NodeJS.ProcessEnv = process.env): string {
  const explicit = env[HOME_ENV]?.trim();
  return explicit || path.join(os.homedir(), ".tea-ai");
}

export function isGatewayInitialized(homeDir: string): boolean {
  return ["config.yaml", "daemon.json", "usage.db"].some((name) => fs.existsSync(path.join(homeDir, name)));
}

function parseCandidateURL(trimmed: string): URL | undefined {
  let candidate = trimmed;
  if (candidate.startsWith(":")) candidate = `http://127.0.0.1${candidate}`;
  else if (!/^[a-zA-Z][a-zA-Z0-9+.-]*:\/\//.test(candidate)) candidate = `http://${candidate}`;
  try {
    return new URL(candidate);
  } catch {
    return undefined;
  }
}

export function normalizeRoot(raw: string | undefined): string | undefined {
  const trimmed = raw?.trim();
  if (!trimmed) return undefined;
  const parsed = parseCandidateURL(trimmed);
  if (!parsed || (parsed.protocol !== "http:" && parsed.protocol !== "https:")) return undefined;
  if (parsed.username || parsed.password) return undefined;
  const cleanPath = parsed.pathname.replace(/\/+$/, "").replace(/\/v1$/, "");
  parsed.pathname = cleanPath;
  parsed.search = "";
  parsed.hash = "";
  return parsed.toString().replace(/\/+$/, "");
}

export function isLoopbackRoot(root: string): boolean {
  try {
    const host = new URL(root).hostname.toLowerCase().replace(/^\[|\]$/g, "");
    return host === "localhost" || host === "::1" || host === "::ffff:7f00:1" || IPV4_LOOPBACK_RE.test(host);
  } catch {
    return false;
  }
}

function isValidDaemonRecord(v: unknown): v is Record<string, unknown> & { addr: string; token: string } {
  return isPlainObject(v) && typeof v.addr === "string" && typeof v.token === "string";
}

function parseDaemonMetaJSON(raw: string): DaemonMeta | null {
  const parsed: unknown = JSON.parse(raw);
  if (!isValidDaemonRecord(parsed)) return null;
  const token = parsed.token.trim();
  const root = normalizeRoot(parsed.addr);
  if (!token || hasUnsafeControlChars(token) || !root || !isLoopbackRoot(root)) return null;
  const ver = typeof parsed.version === "string" ? parsed.version.trim() : "";
  return { pid: Number(parsed.pid ?? 0), addr: parsed.addr, token, ...(ver ? { version: ver } : {}) };
}

export function readDaemonMeta(homeDir: string): DaemonMeta | null {
  const metaPath = path.join(homeDir, "daemon.json");
  try {
    const st = fs.lstatSync(metaPath);
    if (!st.isFile() || st.isSymbolicLink() || st.size > 65_536) return null;
    return parseDaemonMetaJSON(fs.readFileSync(metaPath, "utf8"));
  } catch {
    return null;
  }
}

interface ParsedSemver {
  readonly major: number;
  readonly minor: number;
  readonly patch: number;
  readonly pre: readonly string[];
}

function parseReleaseSemver(raw?: string): ParsedSemver | null {
  const m = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/.exec(raw?.trim() ?? "");
  if (!m) return null;
  const pre = m[4] ? m[4].split(".") : [];
  if (pre.some((id) => id.toLowerCase() === "dev")) return null;
  return { major: Number(m[1]), minor: Number(m[2]), patch: Number(m[3]), pre };
}

function comparePrePart(a: string, b: string): number {
  const aNum = /^\d+$/.test(a);
  const bNum = /^\d+$/.test(b);
  if (aNum && bNum) return Number(a) - Number(b);
  if (aNum !== bNum) return aNum ? -1 : 1;
  return a < b ? -1 : 1;
}

function comparePrerelease(a: readonly string[], b: readonly string[]): number {
  if (a.length === 0 || b.length === 0) return b.length - a.length;
  for (let i = 0; i < Math.min(a.length, b.length); i += 1) {
    if (a[i] !== b[i]) return comparePrePart(a[i]!, b[i]!);
  }
  return a.length - b.length;
}

export function isOlderDaemonVersion(runningVersion: string | undefined, expectedVersion: string | undefined): boolean {
  const expected = parseReleaseSemver(expectedVersion);
  if (!expected) return false;
  if (!runningVersion?.trim()) return true;
  const running = parseReleaseSemver(runningVersion);
  if (!running) return false;
  if (running.major !== expected.major) return running.major < expected.major;
  if (running.minor !== expected.minor) return running.minor < expected.minor;
  if (running.patch !== expected.patch) return running.patch < expected.patch;
  return comparePrerelease(running.pre, expected.pre) < 0;
}

function runDaemonCommand(state: DaemonRuntimeState, subArgs: readonly string[], timeoutMs: number): Promise<DaemonMeta | null> {
  const bin = state.env[BIN_ENV]?.trim() || state.binPath || "tea-ai";
  const childEnv = { ...state.env, [HOME_ENV]: state.homeDir };
  return new Promise((resolve) => {
    execFile(bin, [...subArgs], { env: childEnv, timeout: timeoutMs, windowsHide: true }, () => {
      resolve(readDaemonMeta(state.homeDir));
    });
  });
}

async function maybeUpgradeDaemon(state: DaemonRuntimeState, meta: DaemonMeta): Promise<DaemonMeta> {
  if (!state.autoRestartOnVersionMismatch || !isOlderDaemonVersion(meta.version, state.expectedVersion)) {
    return meta;
  }
  if (state.upgradeInFlight) return (await state.upgradeInFlight) ?? meta;
  if (state.upgradeAttempted) return meta;
  state.upgradeAttempted = true;
  state.upgradeInFlight = runDaemonCommand(state, ["daemon", "restart", "--json"], UPGRADE_RESTART_TIMEOUT_MS);
  try {
    return (await state.upgradeInFlight) ?? meta;
  } finally {
    state.upgradeInFlight = null;
  }
}

export async function ensureLocalDaemon(state: DaemonRuntimeState, allowSpawn: boolean): Promise<DaemonMeta | null> {
  let meta = readDaemonMeta(state.homeDir);
  if (!meta && allowSpawn && isGatewayInitialized(state.homeDir)) {
    meta = await runDaemonCommand(state, ["daemon", "start", "--json"], SPAWN_TIMEOUT_MS);
  }
  if (!meta) return null;
  return allowSpawn ? maybeUpgradeDaemon(state, meta) : meta;
}

export function redactToken(text: string, token: string): string {
  if (!token || token.length < 4) return sanitizeInline(text);
  const redactedRaw = text.split(token).join("[REDACTED]");
  const clean = sanitizeInline(redactedRaw);
  const cleanTok = sanitizeInline(token);
  return cleanTok && cleanTok.length >= 4 && cleanTok !== token ? clean.split(cleanTok).join("[REDACTED]") : clean;
}

type BoundedReadResult = { readonly ok: true; readonly text: string } | { readonly ok: false };

async function readStreamBounded(
  reader: ReadableStreamDefaultReader<Uint8Array>,
  maxBytes: number,
  failOnExceed: boolean,
): Promise<BoundedReadResult> {
  const chunks: Uint8Array[] = [];
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return { ok: true, text: Buffer.concat(chunks, total).toString("utf8") };
    if (!value) continue;
    if (total + value.byteLength > maxBytes) {
      await reader.cancel().catch(() => {});
      if (failOnExceed) return { ok: false };
      const take = Math.max(0, maxBytes - total);
      if (take > 0) chunks.push(value.subarray(0, take));
      return { ok: true, text: Buffer.concat(chunks, total + take).toString("utf8") };
    }
    total += value.byteLength;
    chunks.push(value);
  }
}

async function readBoundedText(res: Response, maxBytes: number, failOnExceed: boolean): Promise<BoundedReadResult> {
  const declared = Number(res.headers.get("content-length") ?? "");
  if (failOnExceed && Number.isFinite(declared) && declared > maxBytes) {
    await res.body?.cancel().catch(() => {});
    return { ok: false };
  }
  if (res.body) return readStreamBounded(res.body.getReader(), maxBytes, failOnExceed);
  const text = await res.text();
  if (Buffer.byteLength(text, "utf8") <= maxBytes) return { ok: true, text };
  return failOnExceed ? { ok: false } : { ok: true, text: text.slice(0, maxBytes) };
}

function buildRequestInit(method: "GET" | "POST", token: string, body: unknown, options: GatewayRequestOptions): RequestInit {
  const timeout = AbortSignal.timeout(options.timeoutMs ?? HTTP_TIMEOUT_MS);
  const signal = options.signal ? AbortSignal.any([options.signal, timeout]) : timeout;
  const headers: Record<string, string> = { Accept: "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  let payload: string | undefined;
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    payload = JSON.stringify(body);
  }
  return { method, headers, body: payload, signal, redirect: "error" };
}

function errMsg(err: unknown, token: string): string {
  return redactToken(err instanceof Error ? err.message : String(err), token);
}

export async function requestGatewayJson<T>(
  method: "GET" | "POST",
  url: string,
  token: string,
  body?: unknown,
  options: GatewayRequestOptions = {},
): Promise<T> {
  const doFetch = options.fetchImpl ?? fetch;
  let res: Response;
  try {
    res = await doFetch(url, buildRequestInit(method, token, body, options));
  } catch (err) {
    throw new Error(`tea-ai request failed (${url}): ${errMsg(err, token)}`);
  }
  if (!res.ok) {
    const errBody = await readBoundedText(res, MAX_ERROR_BODY_BYTES, false);
    const snippet = errBody.ok ? redactToken(errBody.text, token).slice(0, 200) : "";
    throw new Error(`tea-ai HTTP ${res.status} for ${url}${snippet ? `: ${snippet}` : ""}`);
  }
  const bodyRes = await readBoundedText(res, MAX_HTTP_RESPONSE_BYTES, true);
  if (!bodyRes.ok) throw new Error(`tea-ai response from ${url} exceeded ${MAX_HTTP_RESPONSE_BYTES} bytes`);
  try {
    return JSON.parse(bodyRes.text) as T;
  } catch (err) {
    throw new Error(`tea-ai invalid JSON from ${url}: ${errMsg(err, token).slice(0, 200)}`);
  }
}

export async function fetchCatalogEntries(root: string, token: string, opts?: GatewayRequestOptions): Promise<Record<string, unknown>[]> {
  const raw = await requestGatewayJson<unknown>("GET", `${root}/v1/models`, token, undefined, opts);
  const list = Array.isArray(raw) ? raw : isPlainObject(raw) && Array.isArray(raw.data) ? raw.data : [];
  return list.filter((x): x is Record<string, unknown> => isPlainObject(x) && typeof x.id === "string");
}

export function fetchStatus(root: string, token: string, opts?: GatewayRequestOptions): Promise<TeaAIStatusPayload> {
  return requestGatewayJson<TeaAIStatusPayload>("GET", `${root}/v1/tea-ai/status`, token, undefined, opts);
}

export function fetchUsage(root: string, token: string, range: string, opts?: GatewayRequestOptions): Promise<TeaAIUsagePayload> {
  return requestGatewayJson<TeaAIUsagePayload>("GET", `${root}/v1/tea-ai/usage?range=${encodeURIComponent(range || "24h")}`, token, undefined, opts);
}

export function fetchMe(root: string, token: string, opts?: GatewayRequestOptions): Promise<TeaAIMePayload> {
  return requestGatewayJson<TeaAIMePayload>("GET", `${root}/v1/tea-ai/me`, token, undefined, opts);
}

export function triggerReload(root: string, token: string, opts?: GatewayRequestOptions): Promise<{ reloaded?: boolean }> {
  return requestGatewayJson<{ reloaded?: boolean }>("POST", `${root}/_internal/reload`, token, {}, opts);
}

export function resetCooldown(
  root: string,
  token: string,
  filter: { provider?: string; key_id?: string; model?: string },
  opts?: GatewayRequestOptions,
): Promise<{ cleared?: number }> {
  return requestGatewayJson<{ cleared?: number }>("POST", `${root}/_internal/cooldown/reset`, token, filter, opts);
}
