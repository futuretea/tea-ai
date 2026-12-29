/**
 * Native `@futuretea/tea` extension for `tea-ai`.
 *
 * Design invariants:
 * - Zero npm runtime dependencies (Node.js built-ins only).
 * - Never hooks `before_agent_start` or mutates `systemPrompt` (preserves Prompt Cache).
 * - Subprocess calls strictly use `execFile` with default `shell: false`.
 * - Never writes plaintext bearer tokens or remote API keys into `models.json`.
 */

import os from "node:os";
import path from "node:path";
import { baseUrlFor, normalizeModelForGateway, resolveActiveTeaAIModel, toPiModels, type TeaAIPiModel } from "./catalog.ts";
import { buildAICompletions, dispatchAICommand, type AICommandRuntime } from "./commands.ts";
import {
  API_KEY_ENV,
  DEFAULT_GATEWAY_ROOT,
  ensureLocalDaemon,
  fetchCatalogEntries,
  isLoopbackRoot,
  normalizeRoot,
  PROVIDER_ID,
  PROVIDER_NAME,
  ROOT_ENV,
  resolveHomeDir,
  STORED_MARKER_ENV,
  type DaemonRuntimeState,
  type FetchImpl,
  type GatewayAuthContext,
} from "./daemon-client.ts";
import { TeaAIFooterController, type ExtensionContextLike, type FooterMode, type FooterStdout } from "./footer.ts";
import { isPlainObject, sanitizeInline } from "./fs-atomic.ts";
import { hasStoredTeaAICredentialSync, syncTeaAIModelsJson } from "./models-json.ts";

export * from "./catalog.ts";
export * from "./commands.ts";
export * from "./daemon-client.ts";
export * from "./footer.ts";
export * from "./fs-atomic.ts";
export * from "./models-json.ts";

const TEA_ROUTE_STATE_CHANGED_EVENT = "tea:route-state-changed" as const;

export interface ProviderRefreshContext {
  readonly credential?: unknown;
  readonly stored?: { readonly models: readonly unknown[] };
  readonly allowNetwork: boolean;
  readonly signal: AbortSignal;
  publish(update: { persist?: { models: readonly TeaAIPiModel[]; checkedAt: number }; update: () => void }): Promise<boolean | void>;
}

export interface ProviderLike {
  readonly id: string;
  readonly name: string;
  readonly baseUrl: string;
  readonly auth: {
    readonly apiKey: {
      readonly name: string;
      login(ctx: {
        prompt: (opts: { type: "text" | "secret"; message: string; placeholder?: string }) => Promise<string>;
        notify: (opts: { type: string; message: string }) => void;
        signal?: AbortSignal;
      }): Promise<{ type: "api_key"; key: string; env: Record<string, string> }>;
      check(ctx: { credential?: unknown }): Promise<{ type: "api_key"; source: string }>;
      resolve(ctx: { credential?: unknown }): Promise<{ auth: { apiKey: string }; env: Record<string, string>; source: string }>;
    };
  };
  getModels(): readonly TeaAIPiModel[];
  getAllModels(): readonly TeaAIPiModel[];
  refreshModels(ctx: ProviderRefreshContext): Promise<void>;
  stream?: (model: TeaAIPiModel, context: unknown, opts?: { env?: Record<string, string> }) => unknown;
  streamSimple?: (model: TeaAIPiModel, context: unknown, opts?: { env?: Record<string, string> }) => unknown;
}

export interface ExtensionAPILike {
  readonly events?: { on?: (event: string, listener: () => void) => (() => void) | void };
  on(event: string, handler: (event: Record<string, unknown>, ctx: ExtensionContextLike) => unknown): void;
  registerCommand(
    name: string,
    opts: {
      description: string;
      getArgumentCompletions?: (prefix: string) => Array<{ value: string; label?: string }> | null;
      handler: (args: string, ctx: ExtensionContextLike) => Promise<void> | void;
    },
  ): void;
  registerProvider?(provider: ProviderLike): void;
}

export interface TeaAIExtensionOptions {
  readonly env?: NodeJS.ProcessEnv;
  readonly homeDir?: string;
  readonly agentDir?: string;
  readonly binPath?: string;
  readonly expectedVersion?: string;
  readonly autoRestartOnVersionMismatch?: boolean;
  readonly autoSyncModelsJson?: boolean;
  readonly footer?: FooterMode;
  readonly fetchImpl?: FetchImpl;
  readonly stdout?: FooterStdout;
  readonly now?: () => number;
  readonly stream?: (model: TeaAIPiModel, context: unknown, opts?: unknown) => unknown;
  readonly streamSimple?: (model: TeaAIPiModel, context: unknown, opts?: unknown) => unknown;
}

interface ProviderState {
  readonly daemonState: DaemonRuntimeState;
  readonly agentDir: string;
  readonly fetchImpl?: FetchImpl;
  readonly getAutoSync: () => boolean;
  liveModels: TeaAIPiModel[];
  staged: { root: string; models: TeaAIPiModel[]; fromLogin: boolean } | undefined;
}

function readCredentialParts(credential: unknown): { root?: string; key?: string; stored: boolean } {
  if (!isPlainObject(credential)) return { stored: false };
  const key = typeof credential.key === "string" && credential.key.trim() ? credential.key.trim() : undefined;
  const envRec = isPlainObject(credential.env) ? credential.env : undefined;
  const root = typeof envRec?.[ROOT_ENV] === "string" ? normalizeRoot(envRec[ROOT_ENV]) : undefined;
  return { root, key, stored: envRec?.[STORED_MARKER_ENV] === "1" };
}

async function resolveGatewayAuth(
  daemonState: DaemonRuntimeState,
  agentDir: string,
  credential: unknown,
  allowSpawn: boolean,
): Promise<GatewayAuthContext | null> {
  const env = daemonState.env;
  const parts = readCredentialParts(credential);
  if ((parts.stored || hasStoredTeaAICredentialSync(agentDir)) && parts.key) {
    const root = parts.root ?? normalizeRoot(env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT;
    return { root, token: parts.key, local: isLoopbackRoot(root), stored: true, authMode: { kind: "stored-credential" } };
  }
  const envKey = env[API_KEY_ENV]?.trim();
  if (envKey) {
    const root = normalizeRoot(env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT;
    return { root, token: envKey, local: isLoopbackRoot(root), stored: false, authMode: { kind: "env", envVar: API_KEY_ENV } };
  }
  const meta = await ensureLocalDaemon(daemonState, allowSpawn);
  if (!meta) return null;
  const root = normalizeRoot(meta.addr) ?? DEFAULT_GATEWAY_ROOT;
  return { root, token: meta.token, local: true, stored: false, authMode: { kind: "local-daemon" } };
}

async function performLogin(
  ps: ProviderState,
  loginCtx: {
    prompt: (opts: { type: "text" | "secret"; message: string; placeholder?: string }) => Promise<string>;
    notify: (opts: { type: string; message: string }) => void;
    signal?: AbortSignal;
  },
): Promise<{ type: "api_key"; key: string; env: Record<string, string> }> {
  const defaultRoot = normalizeRoot(ps.daemonState.env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT;
  const entered = (await loginCtx.prompt({ type: "text", message: "tea-ai gateway URL", placeholder: defaultRoot })).trim();
  const root = entered ? normalizeRoot(entered) : defaultRoot;
  if (!root) throw new Error(`Invalid tea-ai URL "${sanitizeInline(entered)}" (expected http(s)://host[:port] without credentials).`);
  const token = (await loginCtx.prompt({ type: "secret", message: "Client API key (tea_sk_...)" })).trim();
  if (!token) {
    throw new Error("Client API key is required for /login tea-ai (local loopback daemon authenticates automatically via daemon.json).");
  }
  loginCtx.notify({ type: "progress", message: `Fetching catalog from ${root}...` });
  const raw = await fetchCatalogEntries(root, token, { signal: loginCtx.signal, fetchImpl: ps.fetchImpl });
  const models = toPiModels(raw as never[], root);
  if (models.length === 0) throw new Error(`tea-ai at ${root} returned no models.`);
  ps.staged = { root, models, fromLogin: true };
  return { type: "api_key", key: token, env: { [ROOT_ENV]: root, [STORED_MARKER_ENV]: "1" } };
}

async function maybeSyncDisk(ps: ProviderState, auth: GatewayAuthContext, models: readonly TeaAIPiModel[], force: boolean): Promise<void> {
  if ((!force && !ps.getAutoSync()) || models.length === 0) return;
  await syncTeaAIModelsJson({ agentDir: ps.agentDir, root: auth.root, models, authMode: auth.authMode }).catch(() => {});
}

async function performRefreshModels(ps: ProviderState, ctx: ProviderRefreshContext): Promise<void> {
  const auth = await resolveGatewayAuth(ps.daemonState, ps.agentDir, ctx.credential, ctx.allowNetwork);
  if (!auth) return;
  if (ps.staged && ps.staged.root === auth.root) {
    const snap = ps.staged;
    ps.staged = undefined;
    await ctx.publish({ persist: { models: snap.models, checkedAt: Date.now() }, update: () => { ps.liveModels = [...snap.models]; } });
    await maybeSyncDisk(ps, auth, snap.models, snap.fromLogin);
    return;
  }
  if (!ctx.allowNetwork || ctx.signal.aborted) return;
  let raw: Record<string, unknown>[];
  try {
    raw = await fetchCatalogEntries(auth.root, auth.token, { signal: ctx.signal, fetchImpl: ps.fetchImpl });
  } catch (err) {
    if (auth.stored || !auth.local) throw err;
    return;
  }
  if (ctx.signal.aborted) return;
  const next = toPiModels(raw as never[], auth.root);
  await ctx.publish({ persist: { models: next, checkedAt: Date.now() }, update: () => { ps.liveModels = [...next]; } });
  await maybeSyncDisk(ps, auth, next, false);
}

function buildProviderAuth(ps: ProviderState): ProviderLike["auth"] {
  return {
    apiKey: {
      name: "tea-ai gateway",
      login: (c) => performLogin(ps, c),
      async check({ credential }) {
        const auth = await resolveGatewayAuth(ps.daemonState, ps.agentDir, credential, false);
        return { type: "api_key", source: auth ? auth.authMode.kind : "local-daemon" };
      },
      async resolve({ credential }) {
        const auth = await resolveGatewayAuth(ps.daemonState, ps.agentDir, credential, true);
        if (!auth) throw new Error("tea-ai daemon is not running and no API key is configured.");
        return {
          auth: { apiKey: auth.token },
          env: { [ROOT_ENV]: auth.root, ...(auth.stored ? { [STORED_MARKER_ENV]: "1" } : {}) },
          source: auth.authMode.kind,
        };
      },
    },
  };
}

function createTeaAIProvider(
  ps: ProviderState,
  streamOpts: { readonly stream?: TeaAIExtensionOptions["stream"]; readonly streamSimple?: TeaAIExtensionOptions["streamSimple"] },
) {
  const resolveReqRoot = (r?: { env?: Record<string, string> }) =>
    normalizeRoot(r?.env?.[ROOT_ENV]) ?? normalizeRoot(ps.daemonState.env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT;
  const provider: ProviderLike = {
    id: PROVIDER_ID,
    name: PROVIDER_NAME,
    baseUrl: baseUrlFor(normalizeRoot(ps.daemonState.env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT, "v1"),
    auth: buildProviderAuth(ps),
    getModels: () => ps.liveModels,
    getAllModels: () => ps.liveModels,
    refreshModels: (ctx) => performRefreshModels(ps, ctx),
    ...(streamOpts.stream ? { stream: (m, c, r) => streamOpts.stream!(normalizeModelForGateway(m, resolveReqRoot(r)), c, r) } : {}),
    ...(streamOpts.streamSimple ? { streamSimple: (m, c, r) => streamOpts.streamSimple!(normalizeModelForGateway(m, resolveReqRoot(r)), c, r) } : {}),
  };
  return {
    provider,
    liveModels: () => ps.liveModels,
    stageCatalogSnapshot: (root: string, models: readonly TeaAIPiModel[]) => {
      const copy = [...models];
      ps.staged = { root, models: copy, fromLogin: false };
      ps.liveModels = copy;
    },
  };
}

function isStoredSource(s: string | undefined): boolean {
  return s === "stored" || s === "stored-credential";
}

function classifyRegistryAuthMode(
  source: string | undefined,
  statusSource: string | undefined,
  hasStoredMarker: boolean,
): { readonly stored: boolean; readonly authMode: GatewayAuthContext["authMode"] } {
  const eff = source || statusSource || "";
  if (eff === "local-daemon") return { stored: false, authMode: { kind: "local-daemon" } };
  if (hasStoredMarker || isStoredSource(eff)) {
    return { stored: true, authMode: { kind: "stored-credential" } };
  }
  return { stored: false, authMode: { kind: "env", envVar: API_KEY_ENV } };
}

async function resolveContextAuth(
  ctx: ExtensionContextLike,
  daemonState: DaemonRuntimeState,
  agentDir: string,
  allowSpawn: boolean,
): Promise<GatewayAuthContext | null> {
  const statusSource = ctx.modelRegistry?.getProviderAuthStatus?.(PROVIDER_ID)?.source;
  const canQueryRegistry = allowSpawn || isStoredSource(statusSource) || hasStoredTeaAICredentialSync(agentDir);
  if (canQueryRegistry && typeof ctx.modelRegistry?.getProviderAuth === "function") {
    try {
      const resolved = await ctx.modelRegistry.getProviderAuth(PROVIDER_ID);
      const key = resolved?.auth?.apiKey?.trim();
      if (key) {
        const root = normalizeRoot(resolved?.env?.[ROOT_ENV]) ?? normalizeRoot(daemonState.env[ROOT_ENV]) ?? DEFAULT_GATEWAY_ROOT;
        const { stored, authMode } = classifyRegistryAuthMode(resolved?.source, statusSource, resolved?.env?.[STORED_MARKER_ENV] === "1");
        return { root, token: key, local: isLoopbackRoot(root), stored, authMode };
      }
    } catch {
      return resolveGatewayAuth(daemonState, agentDir, undefined, allowSpawn);
    }
  }
  return resolveGatewayAuth(daemonState, agentDir, undefined, allowSpawn);
}

function bindLifecycleHooks(pi: ExtensionAPILike, footer: TeaAIFooterController): void {
  let unsubRoute: (() => void) | undefined;
  pi.on("session_start", async (_ev, ctx) => {
    const signal = footer.beginSession(ctx);
    unsubRoute?.();
    const unsub = pi.events?.on?.(TEA_ROUTE_STATE_CHANGED_EVENT, () => {
      const live = footer.getLiveContext();
      if (live) void footer.refreshFooter(live, { force: true }).catch(() => {});
    });
    unsubRoute = typeof unsub === "function" ? unsub : undefined;
    if (resolveActiveTeaAIModel(ctx)) await footer.refreshFooter(ctx, { force: true, signal });
  });
  pi.on("model_select", async (_ev, ctx) => footer.refreshFooter(ctx, { force: true }));
  pi.on("session_tree", async (_ev, ctx) => footer.refreshFooter(ctx, { force: true }));
  pi.on("turn_end", async (_ev, ctx) => footer.refreshFooter(ctx));
  pi.on("agent_end", async (_ev, ctx) => footer.refreshFooter(ctx));
  pi.on("session_shutdown", () => {
    unsubRoute?.();
    unsubRoute = undefined;
    footer.shutdown();
  });
}

function initDaemonState(opts: TeaAIExtensionOptions, env: NodeJS.ProcessEnv): DaemonRuntimeState {
  return {
    homeDir: opts.homeDir?.trim() || resolveHomeDir(env),
    env,
    binPath: opts.binPath?.trim() || "",
    expectedVersion: opts.expectedVersion?.trim() || "",
    autoRestartOnVersionMismatch: opts.autoRestartOnVersionMismatch ?? true,
    fetchImpl: opts.fetchImpl,
    upgradeAttempted: false,
    upgradeInFlight: null,
  };
}

export function registerTeaAIExtension(pi: ExtensionAPILike, opts: TeaAIExtensionOptions = {}): void {
  const env = opts.env ?? process.env;
  const agentDir = opts.agentDir?.trim() || path.join(os.homedir(), ".tea");
  let footerMode: FooterMode = opts.footer ?? "compact";
  const autoSync = opts.autoSyncModelsJson ?? false;
  const daemonState = initDaemonState(opts, env);
  const ps: ProviderState = {
    daemonState,
    agentDir,
    fetchImpl: opts.fetchImpl,
    getAutoSync: () => autoSync,
    liveModels: [],
    staged: undefined,
  };
  const handle = createTeaAIProvider(ps, { stream: opts.stream, streamSimple: opts.streamSimple });
  pi.registerProvider?.(handle.provider);

  const authResolver = (ctx: ExtensionContextLike, allowSpawn = false) =>
    resolveContextAuth(ctx, daemonState, agentDir, allowSpawn);
  const footer = new TeaAIFooterController({
    stdout: opts.stdout ?? process.stdout,
    fetchImpl: opts.fetchImpl,
    now: opts.now ?? Date.now,
    getFooterMode: () => footerMode,
    resolveContextAuth: authResolver,
  });
  const runtime: AICommandRuntime = {
    agentDir,
    fetchImpl: opts.fetchImpl,
    getManagementSecret: () => env.TEA_AI_MANAGEMENT_SECRET?.trim() || undefined,
    getFooterMode: () => footerMode,
    setFooterMode: (m) => { footerMode = m; },
    resolveContextAuth: authResolver,
    stageCatalogSnapshot: handle.stageCatalogSnapshot,
    refreshFooter: (ctx, o) => footer.refreshFooter(ctx, o),
    repaintFooter: (ctx) => footer.repaint(ctx),
  };

  bindLifecycleHooks(pi, footer);
  pi.registerCommand("ai", {
    description: "Inspect and manage tea-ai gateway: /ai [status|models|sync|reload|cooldown reset|usage|me|footer]",
    getArgumentCompletions: buildAICompletions,
    handler: (args, ctx) => dispatchAICommand(args, ctx, runtime),
  });
}

export default registerTeaAIExtension;
