/**
 * Maps tea-ai `GET /v1/models` entries into Pi/@futuretea/tea model definitions
 * with per-model native protocol selection, exact decimal pricing, adaptive
 * thinking hints, thinkingLevelMap, and `tea/<id>` virtual-route resolution.
 */

import { PROVIDER_ID } from "./daemon-client.ts";
import { hasUnsafeControlChars, isPlainObject, sanitizeInline } from "./fs-atomic.ts";

export const DEFAULT_CONTEXT_WINDOW = 128_000;
export const DEFAULT_MAX_TOKENS = 16_384;
export const PI_THINKING_LEVELS = ["off", "minimal", "low", "medium", "high", "xhigh", "max"] as const;

export type TeaAIApi = "openai-completions" | "openai-responses" | "anthropic-messages" | "google-generative-ai";

export interface OpenRouterPricingLike {
  readonly prompt?: string | number;
  readonly completion?: string | number;
  readonly input_cache_read?: string | number;
  readonly input_cache_write?: string | number;
}

export interface TeaAIModelEntry {
  readonly id: string;
  readonly owned_by?: string;
  readonly display_name?: string;
  readonly name?: string;
  readonly context_length?: number;
  readonly context_window?: number;
  readonly max_input_tokens?: number;
  readonly max_output_tokens?: number;
  readonly reasoning?: boolean;
  readonly reasoning_levels?: readonly string[];
  readonly supported_reasoning_levels?: readonly { readonly effort?: string }[];
  readonly modalities?: { readonly input?: readonly string[] };
  readonly native_endpoints?: readonly string[];
  readonly pricing?: OpenRouterPricingLike;
}

export interface PiModelCost {
  readonly input: number;
  readonly output: number;
  readonly cacheRead: number;
  readonly cacheWrite: number;
}

export type ThinkingLevelMap = Partial<Record<(typeof PI_THINKING_LEVELS)[number], string | null>>;

export interface TeaAIPiModel {
  readonly id: string;
  readonly name: string;
  readonly api: TeaAIApi;
  readonly provider: typeof PROVIDER_ID;
  readonly baseUrl: string;
  readonly reasoning: boolean;
  readonly input: readonly ("text" | "image")[];
  readonly cost: PiModelCost;
  readonly contextWindow: number;
  readonly maxTokens: number;
  readonly thinkingLevelMap?: ThinkingLevelMap;
  readonly compat?: Record<string, unknown>;
  readonly teaAIOwnedBy?: string;
}

export function selectNativeProtocol(nativeEndpoints: readonly string[] | undefined): {
  readonly api: TeaAIApi;
  readonly endpoint: "root" | "v1" | "v1beta";
} {
  const eps = Array.isArray(nativeEndpoints) ? nativeEndpoints : [];
  if (eps.includes("/v1/responses")) return { api: "openai-responses", endpoint: "v1" };
  if (eps.includes("/v1/messages")) return { api: "anthropic-messages", endpoint: "root" };
  if (eps.includes("/v1/chat/completions")) return { api: "openai-completions", endpoint: "v1" };
  if (eps.includes("/v1beta/models")) return { api: "google-generative-ai", endpoint: "v1beta" };
  return { api: "openai-completions", endpoint: "v1" };
}

export function baseUrlFor(root: string, endpoint: "root" | "v1" | "v1beta"): string {
  const clean = root.replace(/\/+$/, "");
  if (endpoint === "root") return clean;
  if (endpoint === "v1beta") return `${clean}/v1beta`;
  return `${clean}/v1`;
}

export function normalizeModelForGateway<T extends { readonly api?: string; readonly baseUrl?: string }>(
  model: T,
  root: string,
): T {
  const ep = model.api === "anthropic-messages" ? "root" : model.api === "google-generative-ai" ? "v1beta" : "v1";
  const expected = baseUrlFor(root, ep);
  return model.baseUrl === expected ? model : { ...model, baseUrl: expected };
}

function finalizePerMillion(scaled: number): number {
  if (!Number.isFinite(scaled) || scaled <= 0) return 0;
  const rounded = Number(scaled.toPrecision(12));
  return Number.isFinite(rounded) && rounded > 0 ? rounded : 0;
}

function shiftDecimalBy6(whole: string, frac: string): number {
  const padded = frac.padEnd(6, "0");
  const shiftedWhole = (whole + padded.slice(0, 6)).replace(/^0+(?=\d)/, "");
  const shiftedFrac = padded.slice(6).replace(/0+$/, "");
  const value = Number(shiftedFrac ? `${shiftedWhole}.${shiftedFrac}` : shiftedWhole);
  return Number.isFinite(value) && value > 0 ? value : 0;
}

/** Exact decimal-point shift by 6 places (USD/token -> USD/1M tokens) without float drift. */
export function perTokenToPerMillion(raw: unknown): number {
  if (typeof raw === "number") return finalizePerMillion(raw * 1_000_000);
  if (typeof raw !== "string") return 0;
  const trimmed = raw.trim();
  if (!trimmed) return 0;
  const plain = /^(\d+)(?:\.(\d+))?$/.exec(trimmed);
  if (plain) return shiftDecimalBy6(plain[1] ?? "0", plain[2] ?? "");
  return finalizePerMillion(Number(trimmed) * 1_000_000);
}

export function parseModelCost(pricing: OpenRouterPricingLike | undefined): PiModelCost {
  if (!isPlainObject(pricing)) return { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 };
  return {
    input: perTokenToPerMillion(pricing.prompt),
    output: perTokenToPerMillion(pricing.completion),
    cacheRead: perTokenToPerMillion(pricing.input_cache_read),
    cacheWrite: perTokenToPerMillion(pricing.input_cache_write),
  };
}

const CLAUDE_VERSION_RE = /(?:^|[/:_-])(?:claude-)?(?:opus|sonnet|haiku|mythos)-(\d+)(?:[-.](\d{1,2}))?(?:[^0-9]|$)/i;
const ANTHROPIC_FAMILY_RE = /(?:^|[/:_-])(?:claude-|opus-|sonnet-|haiku-|mythos-)/i;
const GLM_ADAPTIVE_RE = /glm-5\.[23](?:$|[-.:/[])/i;
const GEMINI_GEN_RE = /gemini-(\d+)(?:$|[-.:/[])/i;

export function thinksOnlyWhenAsked(modelId: string): boolean {
  return ANTHROPIC_FAMILY_RE.test(modelId) || CLAUDE_VERSION_RE.test(modelId);
}

export function asksAdaptively(modelId: string): boolean {
  const claude = CLAUDE_VERSION_RE.exec(modelId);
  if (claude) {
    const major = Number(claude[1]);
    const minor = Number(claude[2] ?? 0);
    if (major > 4 || (major === 4 && minor >= 6)) return true;
  }
  if (GLM_ADAPTIVE_RE.test(modelId)) return true;
  const gemini = GEMINI_GEN_RE.exec(modelId);
  return Boolean(gemini && Number(gemini[1]) >= 3);
}

export function extractReasoningEfforts(entry: TeaAIModelEntry): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const push = (raw: unknown) => {
    if (typeof raw !== "string") return;
    const norm = raw.trim().toLowerCase();
    if (!norm || seen.has(norm)) return;
    seen.add(norm);
    out.push(norm);
  };
  if (Array.isArray(entry.reasoning_levels)) entry.reasoning_levels.forEach(push);
  if (Array.isArray(entry.supported_reasoning_levels)) {
    for (const item of entry.supported_reasoning_levels) {
      if (isPlainObject(item)) push(item.effort);
    }
  }
  return out;
}

export function buildThinkingLevelMap(efforts: readonly string[], allowImplicitOff: boolean): ThinkingLevelMap | undefined {
  if (efforts.length === 0) return undefined;
  const set = new Set(efforts);
  const map: ThinkingLevelMap = {};
  for (const level of PI_THINKING_LEVELS) {
    if (level === "off") map.off = set.has("none") ? "none" : set.has("off") ? "off" : null;
    else map[level] = set.has(level) ? level : null;
  }
  if (allowImplicitOff && map.off === null) delete map.off;
  return map;
}

function positiveInt(v: unknown): number | undefined {
  return typeof v === "number" && Number.isFinite(v) && v > 0 ? Math.floor(v) : undefined;
}

function resolveModelLimits(entry: TeaAIModelEntry): { readonly contextWindow: number; readonly maxTokens: number } {
  const contextWindow =
    positiveInt(entry.context_length) ??
    positiveInt(entry.context_window) ??
    positiveInt(entry.max_input_tokens) ??
    DEFAULT_CONTEXT_WINDOW;
  const maxTokens = Math.min(positiveInt(entry.max_output_tokens) ?? DEFAULT_MAX_TOKENS, contextWindow);
  return { contextWindow, maxTokens };
}

function resolveModelDisplayName(entry: TeaAIModelEntry, fallbackId: string): string {
  const disp = typeof entry.display_name === "string" ? sanitizeInline(entry.display_name) : "";
  if (disp) return disp;
  const name = typeof entry.name === "string" ? sanitizeInline(entry.name) : "";
  return name || fallbackId;
}

function resolveModelInputModalities(entry: TeaAIModelEntry): readonly ("text" | "image")[] {
  const raw = Array.isArray(entry.modalities?.input) ? entry.modalities.input : [];
  const filtered = raw.filter((m): m is "text" | "image" => m === "text" || m === "image");
  return filtered.length > 0 ? filtered : ["text"];
}

function resolveSafeOwner(raw: unknown): string | undefined {
  if (typeof raw !== "string") return undefined;
  const trimmed = raw.trim();
  if (!trimmed || hasUnsafeControlChars(trimmed)) return undefined;
  return sanitizeInline(trimmed) || undefined;
}

function buildModelCompat(api: TeaAIApi, modelId: string): Record<string, unknown> | undefined {
  if (api === "openai-responses") return { supportsStrictMode: true, supportsOpenAIGrammarTools: true };
  if (api === "anthropic-messages") {
    return {
      sendSessionAffinityHeaders: true,
      ...(asksAdaptively(modelId) ? { forceAdaptiveThinking: true } : {}),
    };
  }
  if (api === "openai-completions") return { sendSessionAffinityHeaders: true };
  return undefined;
}

export function toPiModel(entry: TeaAIModelEntry, root: string): TeaAIPiModel | undefined {
  const id = typeof entry?.id === "string" ? entry.id.trim() : "";
  if (!id || hasUnsafeControlChars(id)) return undefined;
  const { api, endpoint } = selectNativeProtocol(entry.native_endpoints);
  const efforts = extractReasoningEfforts(entry);
  const { contextWindow, maxTokens } = resolveModelLimits(entry);
  const thinkingLevelMap = buildThinkingLevelMap(efforts, api === "anthropic-messages" && thinksOnlyWhenAsked(id));
  const compat = buildModelCompat(api, id);
  const ownedBy = resolveSafeOwner(entry.owned_by);
  return {
    id,
    name: resolveModelDisplayName(entry, id),
    api,
    provider: PROVIDER_ID,
    baseUrl: baseUrlFor(root, endpoint),
    reasoning: entry.reasoning === true || efforts.length > 0,
    input: resolveModelInputModalities(entry),
    cost: parseModelCost(entry.pricing),
    contextWindow,
    maxTokens,
    ...(thinkingLevelMap ? { thinkingLevelMap } : {}),
    ...(compat ? { compat } : {}),
    ...(ownedBy ? { teaAIOwnedBy: ownedBy } : {}),
  };
}

export function toPiModels(entries: readonly TeaAIModelEntry[], root: string): TeaAIPiModel[] {
  const seen = new Set<string>();
  const out: TeaAIPiModel[] = [];
  for (const e of entries) {
    const model = toPiModel(e, root);
    if (!model) continue;
    const key = model.id.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(model);
  }
  return out;
}

export interface ActiveTeaAIModel {
  readonly modelId: string;
  readonly viaRoute?: string;
}

const VIRTUAL_STATE_ENTRY = "pi.virtual-model-state";

function readContextModel(ctx: unknown): { readonly provider: string; readonly id: string; readonly api?: string } | undefined {
  if (!isPlainObject(ctx)) return undefined;
  let model: unknown;
  try {
    model = ctx.model;
  } catch {
    return undefined;
  }
  if (!isPlainObject(model) || typeof model.provider !== "string" || typeof model.id !== "string") return undefined;
  const api = typeof model.api === "string" ? model.api : undefined;
  return { provider: model.provider, id: model.id, api };
}

function extractMatchingVirtualRef(entry: unknown, routeProvider: string, routeId: string): string | undefined {
  if (!isPlainObject(entry) || entry.type !== "custom" || entry.customType !== VIRTUAL_STATE_ENTRY) return undefined;
  const data = entry.data;
  if (!isPlainObject(data) || data.provider !== routeProvider || data.modelId !== routeId) return undefined;
  if (!isPlainObject(data.state) || typeof data.state.modelRef !== "string") return undefined;
  return data.state.modelRef.trim() || undefined;
}

function readVirtualRouteTarget(ctx: Record<string, unknown>, routeProvider: string, routeId: string): string | undefined {
  const sm = ctx.sessionManager as { getBranch?: () => readonly unknown[] } | undefined;
  if (typeof sm?.getBranch !== "function") return undefined;
  let entries: readonly unknown[];
  try {
    entries = sm.getBranch();
  } catch {
    return undefined;
  }
  for (let i = entries.length - 1; i >= 0; i -= 1) {
    const ref = extractMatchingVirtualRef(entries[i], routeProvider, routeId);
    if (ref) return ref;
  }
  return undefined;
}

/**
 * Resolves the active tea-ai model directly (`tea-ai/<id>`) or indirectly
 * through `@futuretea/tea`'s smart virtual router (`tea/<routeId>`, `pi-virtual`).
 */
export function resolveActiveTeaAIModel(ctx: unknown): ActiveTeaAIModel | undefined {
  const model = readContextModel(ctx);
  if (!model) return undefined;
  if (model.provider === PROVIDER_ID) {
    const id = sanitizeInline(model.id);
    return id ? { modelId: id } : undefined;
  }
  if (model.provider !== "tea" || model.api !== "pi-virtual") return undefined;
  const routeId = sanitizeInline(model.id);
  if (!routeId) return undefined;
  const ref = readVirtualRouteTarget(ctx as Record<string, unknown>, "tea", routeId);
  const prefix = `${PROVIDER_ID}/`;
  if (!ref || !ref.toLowerCase().startsWith(prefix)) return undefined;
  const targetId = sanitizeInline(ref.slice(prefix.length));
  return targetId ? { modelId: targetId, viaRoute: routeId } : undefined;
}
