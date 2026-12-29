/**
 * `/ai` slash command family and Tab argument completions for the
 * `@futuretea/tea` tea-ai extension.
 */

import { toPiModels, type TeaAIPiModel } from "./catalog.ts";
import {
  fetchCatalogEntries,
  fetchMe,
  fetchStatus,
  fetchUsage,
  PROVIDER_ID,
  resetCooldown,
  triggerReload,
  type FetchImpl,
  type GatewayAuthContext,
  type TeaAIMePayload,
  type TeaAIStatusPayload,
} from "./daemon-client.ts";
import { formatCompactTokens, formatUSD, type ExtensionContextLike, type FooterMode } from "./footer.ts";
import { sanitizeInline } from "./fs-atomic.ts";
import { removeTeaAIModelsJson, syncTeaAIModelsJson } from "./models-json.ts";

export interface AICommandRuntime {
  readonly agentDir: string;
  readonly fetchImpl?: FetchImpl;
  readonly getManagementSecret?: () => string | undefined;
  getFooterMode(): FooterMode;
  setFooterMode(mode: FooterMode): void;
  resolveContextAuth(ctx: ExtensionContextLike, allowSpawn?: boolean): Promise<GatewayAuthContext | null>;
  stageCatalogSnapshot(root: string, models: readonly TeaAIPiModel[]): void;
  refreshFooter(ctx: ExtensionContextLike, opts?: { force?: boolean; signal?: AbortSignal }): Promise<void>;
  repaintFooter(ctx?: ExtensionContextLike): void;
}

export const AI_SUBCOMMANDS: readonly { readonly value: string; readonly label: string }[] = [
  { value: "status", label: "status — show daemon health, cooldowns, and 24h usage" },
  { value: "models", label: "models — list available gateway models" },
  { value: "sync", label: "sync — atomically sync providers.tea-ai into models.json" },
  { value: "reload", label: "reload — hot-reload tea-ai config.yaml" },
  { value: "cooldown", label: "cooldown reset [provider] — clear active upstream cooldowns" },
  { value: "usage", label: "usage [24h|7d|30d] — show token and USD ledger summary" },
  { value: "me", label: "me — show active API key role and budget usage" },
  { value: "footer", label: "footer [compact|full|off] — configure status bar density" },
  { value: "help", label: "help — show /ai command reference" },
];

export const AI_HELP_LINES: readonly string[] = [
  "/ai status                   Show gateway health, mode, cooldowns, and 24h spend",
  "/ai models                   Refresh and list available tea-ai models",
  "/ai sync [remove]            Sync (or remove) providers.tea-ai in models.json",
  "/ai reload                   Hot-reload tea-ai config.yaml without downtime",
  "/ai cooldown reset [prov]    Clear active cooldowns (all or for one provider)",
  "/ai usage [24h|7d|30d]       Show token and USD usage summary",
  "/ai me                       Show current key identity, role, and budget usage",
  "/ai footer [compact|full|off] Set footer telemetry density",
];

const SUBARG_COMPLETIONS: Record<string, Array<{ value: string; label?: string }>> = {
  cooldown: [{ value: "cooldown reset", label: "clear active cooldowns" }],
  sync: [{ value: "sync remove", label: "remove providers.tea-ai from models.json" }],
  footer: ["compact", "full", "off"].map((m) => ({ value: `footer ${m}`, label: `set footer to ${m}` })),
  usage: ["24h", "7d", "30d"].map((r) => ({ value: `usage ${r}`, label: `usage over ${r}` })),
};

export function buildAICompletions(prefix: string): Array<{ value: string; label?: string }> | null {
  const trimmed = prefix.trimStart().toLowerCase();
  const spaceIdx = trimmed.indexOf(" ");
  if (spaceIdx < 0) {
    const matched = AI_SUBCOMMANDS.filter((c) => c.value.startsWith(trimmed));
    return matched.length > 0 ? matched.map((c) => ({ value: c.value, label: c.label })) : null;
  }
  const candidates = SUBARG_COMPLETIONS[trimmed.slice(0, spaceIdx)];
  if (!candidates) return null;
  const matched = candidates.filter((c) => c.value.startsWith(trimmed));
  return matched.length > 0 ? matched : null;
}

function notify(ctx: ExtensionContextLike, lines: readonly string[], level: "info" | "warning" | "error" = "info"): void {
  const msg = lines.join("\n").trim();
  if (!msg) return;
  try {
    ctx.ui?.notify?.(msg, level);
  } catch {
    return;
  }
}

function formatErr(err: unknown): string {
  return sanitizeInline(err instanceof Error ? err.message : String(err));
}

function isHttp403(err: unknown): boolean {
  return err instanceof Error && /^tea-ai HTTP 403\b/.test(err.message);
}

function formatMeLines(me: TeaAIMePayload): string[] {
  return [
    `tea-ai caller: ${sanitizeInline(me.name ?? me.key_id ?? "local")} (role=${sanitizeInline(me.role ?? "admin")})`,
    `Today: ${formatCompactTokens(me.used?.day?.tokens)} tok · ${formatUSD(me.used?.day?.usd)} · in-flight=${me.in_flight ?? 0}`,
  ];
}

async function requireAuth(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<GatewayAuthContext | null> {
  const auth = await rt.resolveContextAuth(ctx, true);
  if (!auth) {
    notify(ctx, ["tea-ai gateway is unavailable. Run `tea-ai init` or `/login tea-ai` to connect."], "warning");
  }
  return auth;
}

function formatUsage24hLine(u: TeaAIStatusPayload["usage_24h"]): string | null {
  if (!u) return null;
  const totalTok =
    (u.input_tokens ?? 0) +
    (u.output_tokens ?? 0) +
    (u.cache_read_tokens ?? 0) +
    (u.cache_write_tokens ?? 0);
  const tok = formatCompactTokens(totalTok);
  return `24h usage: ${u.requests ?? 0} req · ${tok} tok · ${formatUSD(u.cost_usd)}`;
}

function formatStatusLines(root: string, st: TeaAIStatusPayload): string[] {
  const mode = sanitizeInline(st.mode ?? "local") + (st.safe_mode ? ", safe_mode" : "");
  const lines = [
    `tea-ai ${sanitizeInline(st.version ?? "unknown")} · ${root} (${mode})`,
    `Providers: ${st.providers_count ?? 0} · Groups: ${st.groups_count ?? 0} · Cooldowns: ${st.cooldowns?.length ?? 0} · In-flight: ${st.in_flight?.length ?? 0}`,
  ];
  const usageLine = formatUsage24hLine(st.usage_24h);
  if (usageLine) lines.push(usageLine);
  return lines;
}

async function handleStatusCmd(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  try {
    const st = await fetchStatus(auth.root, auth.token, { fetchImpl: rt.fetchImpl });
    notify(ctx, formatStatusLines(auth.root, st));
  } catch (err) {
    if (isHttp403(err)) {
      try {
        const me = await fetchMe(auth.root, auth.token, { fetchImpl: rt.fetchImpl });
        notify(ctx, [
          ...formatMeLines(me),
          "Note: Global status requires admin/readonly role or local daemon.",
        ]);
        return;
      } catch (meErr) {
        notify(
          ctx,
          [`Failed to query tea-ai status (${formatErr(err)}); fallback /v1/tea-ai/me failed: ${formatErr(meErr)}`],
          "warning",
        );
        return;
      }
    }
    notify(ctx, [`Failed to query tea-ai status: ${formatErr(err)}`], "warning");
  }
}

async function handleModelsCmd(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  try {
    const raw = await fetchCatalogEntries(auth.root, auth.token, { fetchImpl: rt.fetchImpl });
    const models = toPiModels(raw as never[], auth.root);
    rt.stageCatalogSnapshot(auth.root, models);
    await ctx.modelRegistry?.refresh?.({ providers: [PROVIDER_ID], allowNetwork: false }).catch(() => {});
    const preview = models.slice(0, 15).map((m) => `- ${m.id} (${m.api})`);
    if (models.length > 15) preview.push(`... and ${models.length - 15} more`);
    notify(ctx, [`tea-ai catalog (${models.length} models):`, ...preview]);
  } catch (err) {
    notify(ctx, [`Failed to fetch models: ${formatErr(err)}`], "warning");
  }
}

async function handleSyncRemove(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  try {
    const res = await removeTeaAIModelsJson(rt.agentDir);
    await ctx.modelRegistry?.refresh?.({ providers: [PROVIDER_ID], allowNetwork: false }).catch(() => {});
    notify(ctx, [res.removed ? `Removed providers.tea-ai from ${res.path}.` : `No providers.tea-ai block in ${res.path}.`]);
  } catch (err) {
    notify(ctx, [`Failed to remove models.json block: ${formatErr(err)}`], "warning");
  }
}

async function handleSyncCmd(ctx: ExtensionContextLike, rt: AICommandRuntime, rest: readonly string[]): Promise<void> {
  if ((rest[0] ?? "").toLowerCase() === "remove") {
    await handleSyncRemove(ctx, rt);
    return;
  }
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  try {
    const raw = await fetchCatalogEntries(auth.root, auth.token, { fetchImpl: rt.fetchImpl });
    const models = toPiModels(raw as never[], auth.root);
    rt.stageCatalogSnapshot(auth.root, models);
    const res = await syncTeaAIModelsJson({ agentDir: rt.agentDir, root: auth.root, models, authMode: auth.authMode });
    await ctx.modelRegistry?.refresh?.({ providers: [PROVIDER_ID], allowNetwork: false }).catch(() => {});
    notify(ctx, [res.changed ? `Synced ${res.models} models to ${res.path}.` : `${res.path} already up to date (${res.models} models).`]);
  } catch (err) {
    notify(ctx, [`Failed to sync models.json: ${formatErr(err)}`], "warning");
  }
}

function resolveManagementToken(auth: GatewayAuthContext, rt: AICommandRuntime): string | null {
  if (auth.authMode.kind === "local-daemon") return auth.token;
  const secret = rt.getManagementSecret?.()?.trim();
  return secret || null;
}

async function handleReloadCmd(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  const mgmtToken = resolveManagementToken(auth, rt);
  if (!mgmtToken) {
    notify(
      ctx,
      ["/ai reload requires local daemon access or TEA_AI_MANAGEMENT_SECRET (remote client keys cannot access /_internal/*)."],
      "warning",
    );
    return;
  }
  try {
    const res = await triggerReload(auth.root, mgmtToken, { fetchImpl: rt.fetchImpl });
    notify(ctx, [`tea-ai config reload ok (changed=${Boolean(res.reloaded)}).`]);
  } catch (err) {
    notify(ctx, [`Failed to reload tea-ai: ${formatErr(err)}`], "warning");
  }
}

async function handleCooldownCmd(ctx: ExtensionContextLike, rt: AICommandRuntime, rest: readonly string[]): Promise<void> {
  if ((rest[0] ?? "").toLowerCase() !== "reset") {
    notify(ctx, ["Usage: /ai cooldown reset [provider]"], "warning");
    return;
  }
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  const mgmtToken = resolveManagementToken(auth, rt);
  if (!mgmtToken) {
    notify(
      ctx,
      ["/ai cooldown reset requires local daemon access or TEA_AI_MANAGEMENT_SECRET (remote client keys cannot access /_internal/*)."],
      "warning",
    );
    return;
  }
  try {
    const provider = rest[1] ? sanitizeInline(rest[1]) : undefined;
    const res = await resetCooldown(auth.root, mgmtToken, provider ? { provider } : {}, { fetchImpl: rt.fetchImpl });
    notify(ctx, [`Cleared ${res.cleared ?? 0} cooldown entries.`]);
  } catch (err) {
    notify(ctx, [`Failed to reset cooldowns: ${formatErr(err)}`], "warning");
  }
}

async function handleUsageCmd(ctx: ExtensionContextLike, rt: AICommandRuntime, rest: readonly string[]): Promise<void> {
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  const range = rest[0] || "24h";
  try {
    const rep = await fetchUsage(auth.root, auth.token, range, { fetchImpl: rt.fetchImpl });
    const s = rep.summary;
    const header = `tea-ai usage (${sanitizeInline(rep.range ?? range)}): ${s?.requests ?? 0} req · in=${formatCompactTokens(s?.input_tokens)} out=${formatCompactTokens(s?.output_tokens)} · ${formatUSD(s?.cost_usd)}`;
    const rows = (rep.by_model ?? []).slice(0, 6).map(
      (m) => `- ${sanitizeInline(m.provider ?? "")}/${sanitizeInline(m.model ?? "")}: ${m.requests ?? 0} req · ${formatUSD(m.cost_usd)}`,
    );
    notify(ctx, [header, ...rows]);
  } catch (err) {
    notify(ctx, [`Failed to fetch usage: ${formatErr(err)}`], "warning");
  }
}

async function handleMeCmd(ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  const auth = await requireAuth(ctx, rt);
  if (!auth) return;
  try {
    const me = await fetchMe(auth.root, auth.token, { fetchImpl: rt.fetchImpl });
    notify(ctx, formatMeLines(me));
  } catch (err) {
    notify(ctx, [`Failed to query /v1/tea-ai/me: ${formatErr(err)}`], "warning");
  }
}

async function handleFooterCmd(ctx: ExtensionContextLike, rt: AICommandRuntime, rest: readonly string[]): Promise<void> {
  const norm = rest[0]?.trim().toLowerCase();
  if (!norm) {
    notify(ctx, [`tea-ai footer mode: ${rt.getFooterMode()} (compact | full | off)`]);
    return;
  }
  if (norm !== "compact" && norm !== "full" && norm !== "off") {
    notify(ctx, ["Usage: /ai footer [compact|full|off]"], "warning");
    return;
  }
  rt.setFooterMode(norm);
  rt.repaintFooter(ctx);
  if (norm !== "off") await rt.refreshFooter(ctx, { force: true });
  notify(ctx, [`tea-ai footer set to ${norm}.`]);
}

type CommandHandler = (ctx: ExtensionContextLike, rt: AICommandRuntime, rest: readonly string[]) => Promise<void>;

const COMMAND_HANDLERS: Record<string, CommandHandler> = {
  status: (ctx, rt) => handleStatusCmd(ctx, rt),
  models: (ctx, rt) => handleModelsCmd(ctx, rt),
  sync: handleSyncCmd,
  reload: (ctx, rt) => handleReloadCmd(ctx, rt),
  cooldown: handleCooldownCmd,
  usage: handleUsageCmd,
  me: (ctx, rt) => handleMeCmd(ctx, rt),
  footer: handleFooterCmd,
  help: async (ctx) => notify(ctx, AI_HELP_LINES),
  "--help": async (ctx) => notify(ctx, AI_HELP_LINES),
  "-h": async (ctx) => notify(ctx, AI_HELP_LINES),
};

export async function dispatchAICommand(args: string, ctx: ExtensionContextLike, rt: AICommandRuntime): Promise<void> {
  const tokens = args.trim().split(/\s+/).filter(Boolean);
  const sub = (tokens[0] ?? "status").toLowerCase();
  const handler = COMMAND_HANDLERS[sub];
  if (!handler) {
    notify(ctx, [`Unknown /ai subcommand "${sanitizeInline(sub)}".`, ...AI_HELP_LINES], "warning");
    return;
  }
  await handler(ctx, rt, tokens.slice(1));
}
