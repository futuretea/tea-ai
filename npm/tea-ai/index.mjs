/**
 * @futuretea/tea-ai Node.js entrypoint.
 *
 * Resolves the platform-matched zero-CGO tea-ai binary from 5-platform npm
 * optionalDependencies and exposes the pre-wired @futuretea/tea extension.
 */

import fs from "node:fs";
import { createRequire } from "node:module";

import {
  asksAdaptively,
  baseUrlFor,
  buildAICompletions,
  buildTeaAIProviderBlock,
  buildThinkingLevelMap,
  isGatewayInitialized,
  isLoopbackRoot,
  isOlderDaemonVersion,
  normalizeModelForGateway,
  normalizeRoot,
  parseModelCost,
  perTokenToPerMillion,
  readDaemonMeta,
  registerTeaAIExtension as registerBaseExtension,
  removeTeaAIModelsJson,
  resolveActiveTeaAIModel,
  resolveHomeDir,
  selectNativeProtocol,
  syncTeaAIModelsJson,
  toPiModel,
  toPiModels,
} from "./ext/tea-ai-ext.mjs";

import { SUPPORTED_TARGETS } from "./targets.mjs";

const requireFromHere = createRequire(import.meta.url);
const pkgJson = JSON.parse(fs.readFileSync(new URL("./package.json", import.meta.url), "utf8"));

export const PACKAGE_VERSION = String(pkgJson.version ?? "");

export { SUPPORTED_TARGETS };

export {
  asksAdaptively,
  baseUrlFor,
  buildAICompletions,
  buildTeaAIProviderBlock,
  buildThinkingLevelMap,
  isGatewayInitialized,
  isLoopbackRoot,
  isOlderDaemonVersion,
  normalizeModelForGateway,
  normalizeRoot,
  parseModelCost,
  perTokenToPerMillion,
  readDaemonMeta,
  removeTeaAIModelsJson,
  resolveActiveTeaAIModel,
  resolveHomeDir,
  selectNativeProtocol,
  syncTeaAIModelsJson,
  toPiModel,
  toPiModels,
};

function defaultResolvePkg(specifier) {
  return requireFromHere.resolve(specifier);
}

/**
 * Resolves the executable path for the tea-ai binary:
 * 1. Explicit `TEA_AI_BIN` environment override.
 * 2. Platform-matched optionalDependency package (`@futuretea/tea-ai-<target>`).
 * 3. `null` when unavailable for the current platform.
 */
export function resolveBinaryPath(opts = {}) {
  const env = opts.env ?? process.env;
  const override = env.TEA_AI_BIN?.trim();
  if (override) return override;

  const platform = opts.platform ?? process.platform;
  const arch = opts.arch ?? process.arch;
  const target = SUPPORTED_TARGETS.find((t) => t.os === platform && t.cpu === arch);
  if (!target) return null;

  const resolver = opts.resolvePkg ?? defaultResolvePkg;
  try {
    const resolved = resolver(`${target.pkg}/bin/${target.binName}`);
    return fs.existsSync(resolved) ? resolved : null;
  } catch {
    return null;
  }
}

/**
 * Registers the tea-ai extension on a @futuretea/tea host API, defaulting
 * `binPath` to the bundled platform binary and `expectedVersion` to this
 * package's version for smooth automatic daemon upgrades.
 */
export function registerTeaAIExtension(pi, opts = {}) {
  const env = opts.env ?? process.env;
  const binPath = opts.binPath ?? resolveBinaryPath({ env }) ?? undefined;
  const expectedVersion = opts.expectedVersion ?? PACKAGE_VERSION;
  return registerBaseExtension(pi, { ...opts, env, binPath, expectedVersion });
}

export default registerTeaAIExtension;
