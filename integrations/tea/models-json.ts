/**
 * Safe locked atomic writer & remover for `<agentDir>/models.json` (`providers["tea-ai"]`)
 * plus read-only `auth.json` presence inspection.
 *
 * Security invariant: NEVER writes plaintext local daemon tokens or remote API
 * keys into `models.json`. `env` mode writes `"$TEA_AI_API_KEY"`; `local-daemon`
 * and `stored-credential` modes omit `apiKey` so credentials are resolved from
 * `0600` `daemon.json` or `0600` `auth.json` at runtime.
 */

import { existsSync, readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { baseUrlFor, type TeaAIPiModel } from "./catalog.ts";
import { API_KEY_ENV, PROVIDER_ID, PROVIDER_NAME, type ModelsJsonAuthMode } from "./daemon-client.ts";
import { atomicWriteTextFile, isPlainObject, jsonDeepEqual, parseJsonc, withFileLock } from "./fs-atomic.ts";

export const MODELS_SCHEMA_URL = "https://pi.dev/schemas/models.schema.json" as const;

export interface ModelsJsonModelEntry {
  readonly id: string;
  readonly name: string;
  readonly api: TeaAIPiModel["api"];
  readonly baseUrl: string;
  readonly reasoning: boolean;
  readonly input: readonly string[];
  readonly cost: TeaAIPiModel["cost"];
  readonly contextWindow: number;
  readonly maxTokens: number;
  readonly thinkingLevelMap?: TeaAIPiModel["thinkingLevelMap"];
  readonly compat?: TeaAIPiModel["compat"];
}

export interface TeaAIProviderBlock {
  readonly name: string;
  readonly baseUrl: string;
  readonly api: "openai-completions";
  readonly apiKey?: string;
  readonly compat: { readonly sendSessionAffinityHeaders: true };
  readonly models: readonly ModelsJsonModelEntry[];
}

export interface SyncModelsJsonResult {
  readonly path: string;
  readonly models: number;
  readonly changed: boolean;
}

export interface RemoveModelsJsonResult {
  readonly path: string;
  readonly removed: boolean;
}

export function modelsJsonPath(agentDir: string): string {
  return join(agentDir, "models.json");
}

export function authJsonPath(agentDir: string): string {
  return join(agentDir, "auth.json");
}

export function hasStoredTeaAICredentialSync(agentDir: string): boolean {
  const filePath = authJsonPath(agentDir);
  if (!existsSync(filePath)) return false;
  try {
    const parsed = parseJsonc(readFileSync(filePath, "utf8"));
    if (!isPlainObject(parsed)) return false;
    if (isPlainObject(parsed[PROVIDER_ID])) return true;
    return isPlainObject(parsed.credentials) && isPlainObject(parsed.credentials[PROVIDER_ID]);
  } catch {
    return false;
  }
}

export function toModelsJsonModel(model: TeaAIPiModel): ModelsJsonModelEntry {
  return {
    id: model.id,
    name: model.name,
    api: model.api,
    baseUrl: model.baseUrl,
    reasoning: model.reasoning,
    input: [...model.input],
    cost: { ...model.cost },
    contextWindow: model.contextWindow,
    maxTokens: model.maxTokens,
    ...(model.thinkingLevelMap ? { thinkingLevelMap: { ...model.thinkingLevelMap } } : {}),
    ...(model.compat ? { compat: { ...model.compat } } : {}),
  };
}

function resolvePersistedApiKey(authMode: ModelsJsonAuthMode): string | undefined {
  if (authMode.kind === "env") {
    const envVar = (authMode.envVar ?? API_KEY_ENV).trim();
    return /^[A-Za-z_][A-Za-z0-9_]*$/.test(envVar) ? `$${envVar}` : undefined;
  }
  return undefined;
}

export function buildTeaAIProviderBlock(params: {
  readonly root: string;
  readonly models: readonly TeaAIPiModel[];
  readonly authMode: ModelsJsonAuthMode;
}): TeaAIProviderBlock {
  const apiKey = resolvePersistedApiKey(params.authMode);
  return {
    name: PROVIDER_NAME,
    baseUrl: baseUrlFor(params.root, "v1"),
    api: "openai-completions",
    ...(apiKey !== undefined ? { apiKey } : {}),
    compat: { sendSessionAffinityHeaders: true },
    models: params.models.map(toModelsJsonModel),
  };
}

async function readOptionalModelsFile(filePath: string): Promise<string | undefined> {
  try {
    return await readFile(filePath, "utf8");
  } catch (err) {
    if ((err as NodeJS.ErrnoException)?.code === "ENOENT") return undefined;
    throw err;
  }
}

function parseModelsDocument(raw: string | undefined, filePath: string): {
  readonly document: Record<string, unknown>;
  readonly providers: Record<string, unknown>;
} {
  if (raw === undefined || !raw.trim()) {
    return { document: { $schema: MODELS_SCHEMA_URL, providers: {} }, providers: {} };
  }
  const parsed = parseJsonc(raw);
  if (!isPlainObject(parsed)) throw new Error(`Refusing to overwrite non-object JSON at ${filePath}`);
  if (parsed.providers !== undefined && !isPlainObject(parsed.providers)) {
    throw new Error(`Refusing to overwrite non-object "providers" field at ${filePath}`);
  }
  const providers = isPlainObject(parsed.providers) ? { ...parsed.providers } : {};
  return { document: { ...parsed }, providers };
}

export async function syncTeaAIModelsJson(params: {
  readonly agentDir: string;
  readonly root: string;
  readonly models: readonly TeaAIPiModel[];
  readonly authMode: ModelsJsonAuthMode;
}): Promise<SyncModelsJsonResult> {
  const filePath = modelsJsonPath(params.agentDir);
  const block = buildTeaAIProviderBlock(params);

  return withFileLock(filePath, async () => {
    const raw = await readOptionalModelsFile(filePath);
    const { document, providers } = parseModelsDocument(raw, filePath);
    if (raw !== undefined && jsonDeepEqual(providers[PROVIDER_ID], block)) {
      return { path: filePath, models: block.models.length, changed: false };
    }
    providers[PROVIDER_ID] = block;
    const next: Record<string, unknown> = {
      ...(typeof document.$schema === "string" ? {} : { $schema: MODELS_SCHEMA_URL }),
      ...document,
      providers,
    };
    await atomicWriteTextFile(filePath, `${JSON.stringify(next, null, 2)}\n`);
    return { path: filePath, models: block.models.length, changed: true };
  });
}

export async function removeTeaAIModelsJson(agentDir: string): Promise<RemoveModelsJsonResult> {
  const filePath = modelsJsonPath(agentDir);
  if (!existsSync(filePath)) return { path: filePath, removed: false };
  return withFileLock(filePath, async () => {
    const raw = await readOptionalModelsFile(filePath);
    if (!raw || !raw.trim()) return { path: filePath, removed: false };
    const { document, providers } = parseModelsDocument(raw, filePath);
    if (!Object.hasOwn(providers, PROVIDER_ID)) return { path: filePath, removed: false };
    delete providers[PROVIDER_ID];
    await atomicWriteTextFile(filePath, `${JSON.stringify({ ...document, providers }, null, 2)}\n`);
    return { path: filePath, removed: true };
  });
}

export async function readTeaAIProviderBlock(agentDir: string): Promise<Record<string, unknown> | undefined> {
  try {
    const parsed = parseJsonc(await readFile(modelsJsonPath(agentDir), "utf8"));
    if (!isPlainObject(parsed) || !isPlainObject(parsed.providers)) return undefined;
    const entry = parsed.providers[PROVIDER_ID];
    return isPlainObject(entry) ? entry : undefined;
  } catch {
    return undefined;
  }
}
