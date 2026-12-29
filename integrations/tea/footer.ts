/**
 * Compact width-aware footer controller for `@futuretea/tea` tea-ai extension.
 * Quiet when idle or when the active model (including `tea/<id>` virtual routes)
 * does not resolve to `tea-ai`.
 */

import { resolveActiveTeaAIModel } from "./catalog.ts";
import {
  fetchMe,
  fetchStatus,
  type FetchImpl,
  type GatewayAuthContext,
  type TeaAIMePayload,
  type TeaAIStatusPayload,
} from "./daemon-client.ts";

export type FooterMode = "compact" | "full" | "off";

export const STATUS_KEY = "tea-ai" as const;
export const STATUS_TTL_MS = 10_000;

export interface ExtensionContextLike {
  readonly cwd?: string;
  readonly hasUI?: boolean;
  readonly model?: unknown;
  readonly sessionManager?: { readonly getBranch?: () => readonly unknown[] };
  readonly modelRegistry?: {
    readonly refresh?: (opts: { providers: string[]; allowNetwork: boolean; signal?: AbortSignal }) => Promise<void>;
    readonly getProviderAuth?: (
      id: string,
    ) => Promise<{ auth?: { apiKey?: string }; env?: Record<string, string>; source?: string } | undefined>;
    readonly getProviderAuthStatus?: (id: string) => { source?: string } | undefined;
    readonly getAll?: () => readonly { provider?: string; id?: string }[];
  };
  readonly ui?: {
    readonly notify?: (message: string, level?: "info" | "warning" | "error") => void;
    readonly setStatus?: (key: string, text: string | undefined) => void;
  };
}

export interface FooterStdout {
  readonly columns?: number;
  on?(event: "resize", listener: () => void): unknown;
  off?(event: "resize", listener: () => void): unknown;
}

export interface FooterDeps {
  readonly stdout: FooterStdout;
  readonly fetchImpl?: FetchImpl;
  readonly now: () => number;
  readonly getFooterMode: () => FooterMode;
  readonly resolveContextAuth: (ctx: ExtensionContextLike, allowSpawn?: boolean) => Promise<GatewayAuthContext | null>;
}

interface FooterCache {
  readonly modelId: string;
  readonly fetchedAt: number;
  readonly compact: string;
  readonly wide: string;
}

export function formatUSD(v: number | undefined): string {
  return typeof v === "number" && Number.isFinite(v) ? `$${v.toFixed(4)}` : "$0.0000";
}

export function formatCompactTokens(n: number | undefined): string {
  if (typeof n !== "number" || !Number.isFinite(n) || n <= 0) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`;
  return String(Math.floor(n));
}

function formatFooterForms(
  st: TeaAIStatusPayload | null,
  me: TeaAIMePayload | null,
  viaRoute?: string,
): { readonly compact: string; readonly wide: string } {
  const routeTag = viaRoute ? ` (${viaRoute})` : "";
  if (st) {
    const cools = st.cooldowns?.length ?? 0;
    const usd = formatUSD(st.usage_24h?.cost_usd);
    const coolPart = cools > 0 ? ` cd:${cools}` : "";
    return {
      compact: `ai ${usd}${coolPart}`,
      wide: `tea-ai${routeTag} ${usd} · ${st.usage_24h?.requests ?? 0}req${coolPart}`,
    };
  }
  const usd = formatUSD(me?.used?.day?.usd);
  return { compact: `ai ${usd}`, wide: `tea-ai${routeTag} ${usd}` };
}

function isHttp403(err: unknown): boolean {
  return err instanceof Error && /^tea-ai HTTP 403\b/.test(err.message);
}

export class TeaAIFooterController {
  private readonly deps: FooterDeps;
  private generation = 0;
  private abortCtrl: AbortController | undefined;
  private ctx: ExtensionContextLike | undefined;
  private cache: FooterCache | undefined;
  private lastWritten: string | undefined;
  private statusForbiddenCred: { readonly root: string; readonly token: string } | undefined;

  private readonly onResize = (): void => {
    if (this.ctx && this.cache) this.apply(this.ctx, this.render(this.cache));
  };

  constructor(deps: FooterDeps) {
    this.deps = deps;
  }

  beginSession(ctx: ExtensionContextLike): AbortSignal {
    this.abortCtrl?.abort();
    this.abortCtrl = new AbortController();
    this.generation += 1;
    this.ctx = ctx;
    this.cache = undefined;
    this.statusForbiddenCred = undefined;
    this.apply(ctx, undefined, true);
    this.deps.stdout.off?.("resize", this.onResize);
    this.deps.stdout.on?.("resize", this.onResize);
    return this.abortCtrl.signal;
  }

  shutdown(): void {
    this.generation += 1;
    this.abortCtrl?.abort();
    this.abortCtrl = undefined;
    if (this.ctx) this.apply(this.ctx, undefined, true);
    this.ctx = undefined;
    this.cache = undefined;
    this.lastWritten = undefined;
    this.statusForbiddenCred = undefined;
    this.deps.stdout.off?.("resize", this.onResize);
  }

  getLiveContext(): ExtensionContextLike | undefined {
    return this.ctx;
  }

  repaint(ctx?: ExtensionContextLike): void {
    const target = ctx ?? this.ctx;
    if (!target) return;
    if (this.deps.getFooterMode() === "off") {
      this.generation += 1;
      this.cache = undefined;
      this.apply(target, undefined);
      return;
    }
    this.apply(target, this.render(this.cache));
  }

  private isCacheFresh(modelId: string, force: boolean | undefined): boolean {
    if (force || !this.cache || this.cache.modelId !== modelId) return false;
    return this.deps.now() - this.cache.fetchedAt < STATUS_TTL_MS;
  }

  private isStale(gen: number, signal: AbortSignal | undefined): boolean {
    return gen !== this.generation || Boolean(signal?.aborted);
  }

  private isStatusForbidden(auth: GatewayAuthContext): boolean {
    return this.statusForbiddenCred?.root === auth.root && this.statusForbiddenCred?.token === auth.token;
  }

  private async queryTelemetry(
    auth: GatewayAuthContext,
    gen: number,
    signal: AbortSignal | undefined,
  ): Promise<{ readonly st: TeaAIStatusPayload | null; readonly me: TeaAIMePayload | null }> {
    const opts = { fetchImpl: this.deps.fetchImpl, signal };
    if (this.isStatusForbidden(auth)) {
      const me = await fetchMe(auth.root, auth.token, opts).catch(() => null);
      return { st: null, me };
    }
    try {
      const st = await fetchStatus(auth.root, auth.token, opts);
      if (!this.isStale(gen, signal)) this.statusForbiddenCred = undefined;
      return { st, me: null };
    } catch (err) {
      if (!this.isStale(gen, signal)) {
        this.statusForbiddenCred = isHttp403(err) ? { root: auth.root, token: auth.token } : undefined;
      }
      if (this.isStale(gen, signal)) return { st: null, me: null };
      const me = await fetchMe(auth.root, auth.token, opts).catch(() => null);
      return { st: null, me };
    }
  }

  private async fetchAndApply(
    ctx: ExtensionContextLike,
    active: { readonly modelId: string; readonly viaRoute?: string },
    gen: number,
    signal: AbortSignal | undefined,
  ): Promise<void> {
    const auth = await this.deps.resolveContextAuth(ctx, false);
    if (this.isStale(gen, signal)) return;
    if (!auth) {
      this.apply(ctx, undefined);
      return;
    }
    const { st, me } = await this.queryTelemetry(auth, gen, signal);
    if (this.isStale(gen, signal)) return;
    const forms = st || me ? formatFooterForms(st, me, active.viaRoute) : { compact: "ai off", wide: "tea-ai unreachable" };
    this.cache = { modelId: active.modelId, fetchedAt: this.deps.now(), ...forms };
    this.apply(ctx, this.render(this.cache));
  }

  async refreshFooter(ctx: ExtensionContextLike, opts: { force?: boolean; signal?: AbortSignal } = {}): Promise<void> {
    if (!ctx.hasUI) return;
    this.ctx = ctx;
    const active = this.deps.getFooterMode() === "off" ? undefined : resolveActiveTeaAIModel(ctx);
    if (!active) {
      this.generation += 1;
      this.cache = undefined;
      this.apply(ctx, undefined);
      return;
    }
    if (this.isCacheFresh(active.modelId, opts.force)) {
      this.apply(ctx, this.render(this.cache));
      return;
    }
    const gen = ++this.generation;
    await this.fetchAndApply(ctx, active, gen, opts.signal ?? this.abortCtrl?.signal);
  }

  private render(entry: FooterCache | undefined): string | undefined {
    const mode = this.deps.getFooterMode();
    if (!entry || mode === "off") return undefined;
    if (mode === "compact") return entry.compact;
    const cols = this.deps.stdout.columns ?? 120;
    return cols >= 100 ? entry.wide : entry.compact;
  }

  private apply(ctx: ExtensionContextLike, text: string | undefined, force = false): void {
    if (!force && text === this.lastWritten) return;
    this.lastWritten = text;
    try {
      ctx.ui?.setStatus?.(STATUS_KEY, text);
    } catch {
      return;
    }
  }
}
