export type TeaAIApi = "openai-completions" | "openai-responses" | "anthropic-messages" | "google-generative-ai";
export type FooterMode = "compact" | "full" | "off";

export interface DaemonMeta {
  readonly pid: number;
  readonly addr: string;
  readonly token: string;
  readonly version?: string;
}

export interface TeaAIPiModel {
  readonly id: string;
  readonly name: string;
  readonly api: TeaAIApi;
  readonly provider: "tea-ai";
  readonly baseUrl: string;
  readonly reasoning: boolean;
  readonly input: readonly ("text" | "image")[];
  readonly cost: { readonly input: number; readonly output: number; readonly cacheRead: number; readonly cacheWrite: number };
  readonly contextWindow: number;
  readonly maxTokens: number;
  readonly thinkingLevelMap?: Record<string, string | null | undefined>;
  readonly compat?: Record<string, unknown>;
  readonly teaAIOwnedBy?: string;
}

export interface FooterStdout {
  readonly columns?: number;
  on?(event: "resize", listener: () => void): unknown;
  off?(event: "resize", listener: () => void): unknown;
}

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
  readonly fetchImpl?: typeof fetch;
  readonly stdout?: FooterStdout;
  readonly now?: () => number;
  readonly stream?: (model: TeaAIPiModel, context: unknown, opts?: unknown) => unknown;
  readonly streamSimple?: (model: TeaAIPiModel, context: unknown, opts?: unknown) => unknown;
}

export interface ResolveBinaryOptions {
  readonly env?: NodeJS.ProcessEnv;
  readonly platform?: NodeJS.Platform;
  readonly arch?: string;
  readonly resolvePkg?: (specifier: string) => string;
}

export interface SupportedTarget {
  readonly id: string;
  readonly os: "darwin" | "linux" | "win32";
  readonly cpu: "arm64" | "x64";
  readonly pkg: string;
  readonly goos: "darwin" | "linux" | "windows";
  readonly goarch: "arm64" | "amd64";
  readonly binName: "tea-ai" | "tea-ai.exe";
}

export const PACKAGE_VERSION: string;
export const SUPPORTED_TARGETS: readonly SupportedTarget[];

export function resolveBinaryPath(opts?: ResolveBinaryOptions): string | null;
export function resolveHomeDir(env?: NodeJS.ProcessEnv): string;
export function isGatewayInitialized(homeDir: string): boolean;
export function readDaemonMeta(homeDir: string): DaemonMeta | null;
export function isOlderDaemonVersion(runningVersion: string | undefined, expectedVersion: string | undefined): boolean;
export function normalizeRoot(raw: string | undefined): string | undefined;
export function isLoopbackRoot(root: string): boolean;
export function selectNativeProtocol(nativeEndpoints: readonly string[] | undefined): { readonly api: TeaAIApi; readonly endpoint: "root" | "v1" | "v1beta" };
export function baseUrlFor(root: string, endpoint: "root" | "v1" | "v1beta"): string;
export function normalizeModelForGateway<T extends { readonly api?: string; readonly baseUrl?: string }>(model: T, root: string): T;
export function perTokenToPerMillion(raw: unknown): number;
export function parseModelCost(pricing: Record<string, unknown> | undefined): TeaAIPiModel["cost"];
export function asksAdaptively(modelId: string): boolean;
export function buildThinkingLevelMap(efforts: readonly string[], allowImplicitOff: boolean): Record<string, string | null | undefined> | undefined;
export function toPiModel(entry: Record<string, unknown>, root: string): TeaAIPiModel | undefined;
export function toPiModels(entries: readonly Record<string, unknown>[], root: string): TeaAIPiModel[];
export function resolveActiveTeaAIModel(ctx: unknown): { readonly modelId: string; readonly viaRoute?: string } | undefined;
export function buildAICompletions(prefix: string): Array<{ value: string; label?: string }> | null;
export function buildTeaAIProviderBlock(params: { readonly root: string; readonly models: readonly TeaAIPiModel[]; readonly authMode: { readonly kind: "local-daemon" | "stored-credential" } | { readonly kind: "env"; readonly envVar?: string } }): Record<string, unknown>;
export function syncTeaAIModelsJson(params: { readonly agentDir: string; readonly root: string; readonly models: readonly TeaAIPiModel[]; readonly authMode: { readonly kind: "local-daemon" | "stored-credential" } | { readonly kind: "env"; readonly envVar?: string } }): Promise<{ readonly path: string; readonly models: number; readonly changed: boolean }>;
export function removeTeaAIModelsJson(agentDir: string): Promise<{ readonly path: string; readonly removed: boolean }>;
export function registerTeaAIExtension(pi: ExtensionAPILike, opts?: TeaAIExtensionOptions): void;

export default registerTeaAIExtension;
