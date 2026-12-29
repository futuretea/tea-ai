import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import vm from "node:vm";

import {
  asksAdaptively,
  buildAICompletions,
  buildThinkingLevelMap,
  ensureLocalDaemon,
  isGatewayInitialized,
  isLoopbackRoot,
  isOlderDaemonVersion,
  MAX_HTTP_RESPONSE_BYTES,
  normalizeModelForGateway,
  normalizeRoot,
  parseJsonc,
  perTokenToPerMillion,
  readDaemonMeta,
  registerTeaAIExtension,
  removeTeaAIModelsJson,
  requestGatewayJson,
  resolveActiveTeaAIModel,
  selectNativeProtocol,
  syncTeaAIModelsJson,
  TeaAIFooterController,
  toPiModel,
} from "./tea-ai-ext.ts";

test("catalog: native protocol routing, exact decimal pricing, adaptive thinking, and thinkingLevelMap", () => {
  assert.deepEqual(selectNativeProtocol(["/v1/chat/completions", "/v1/responses"]), {
    api: "openai-responses",
    endpoint: "v1",
  });
  assert.deepEqual(selectNativeProtocol(["/v1/messages"]), {
    api: "anthropic-messages",
    endpoint: "root",
  });
  assert.deepEqual(selectNativeProtocol(["/v1beta/models"]), {
    api: "google-generative-ai",
    endpoint: "v1beta",
  });
  assert.deepEqual(selectNativeProtocol(undefined), {
    api: "openai-completions",
    endpoint: "v1",
  });

  // Exact decimal shift avoids IEEE-754 drift ("0.0000003" -> 0.3, not 0.30000000000000004).
  assert.equal(perTokenToPerMillion("0.0000003"), 0.3);
  assert.equal(perTokenToPerMillion("0.0000025"), 2.5);
  assert.equal(perTokenToPerMillion("0.000015"), 15);

  assert.equal(asksAdaptively("anthropic/claude-opus-4-6"), true);
  assert.equal(asksAdaptively("zhipu/glm-5.2"), true);
  assert.equal(asksAdaptively("gemini/gemini-3-pro"), true);
  assert.equal(asksAdaptively("openai/gpt-5"), false);

  const claude = toPiModel(
    {
      id: "anthropic/claude-sonnet-4-6",
      owned_by: "anthropic",
      native_endpoints: ["/v1/messages"],
      reasoning_levels: ["low", "medium", "high"],
      modalities: { input: ["text", "image"] },
      pricing: { prompt: "0.000003", completion: "0.000015", input_cache_read: "0.0000003" },
      context_length: 200000,
      max_output_tokens: 64000,
    },
    "http://127.0.0.1:3435",
  );
  assert.ok(claude);
  assert.equal(claude.api, "anthropic-messages");
  assert.equal(claude.baseUrl, "http://127.0.0.1:3435");
  assert.deepEqual(claude.cost, { input: 3, output: 15, cacheRead: 0.3, cacheWrite: 0 });
  assert.equal(claude.compat?.forceAdaptiveThinking, true);
  assert.equal(claude.compat?.sendSessionAffinityHeaders, true);
  // Claude allows implicit off on Anthropic Messages (map.off deleted instead of null).
  assert.equal(Object.hasOwn(claude.thinkingLevelMap ?? {}, "off"), false);
  assert.equal(claude.thinkingLevelMap?.high, "high");
  assert.equal(claude.thinkingLevelMap?.xhigh, null);

  const nonClaudeMap = buildThinkingLevelMap(["low", "high"], false);
  assert.equal(nonClaudeMap?.off, null);

  // Control characters in model IDs are rejected.
  assert.equal(toPiModel({ id: "openai/bad\u001b[31m" }, "http://127.0.0.1:3435"), undefined);

  const norm = normalizeModelForGateway({ api: "anthropic-messages", baseUrl: "http://127.0.0.1:3435/v1" }, "http://127.0.0.1:3435");
  assert.equal(norm.baseUrl, "http://127.0.0.1:3435");
});

test("models.json sync preserves sibling providers, refuses symlinks, recovers stale lock, and never writes plaintext secrets", async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-models-"));
  try {
    const modelsPath = path.join(dir, "models.json");
    fs.writeFileSync(
      modelsPath,
      `// existing user config\n{\n  "providers": {\n    "openai": { "apiKey": "$OPENAI_API_KEY", "models": [] }\n  }\n}\n`,
      { mode: 0o600 },
    );
    const model = toPiModel(
      { id: "deepseek/deepseek-chat", native_endpoints: ["/v1/chat/completions"] },
      "http://127.0.0.1:3435",
    );
    assert.ok(model);

    // 1. local-daemon mode omits apiKey completely (no plaintext token on disk).
    const first = await syncTeaAIModelsJson({
      agentDir: dir,
      root: "http://127.0.0.1:3435",
      models: [model],
      authMode: { kind: "local-daemon" },
    });
    assert.equal(first.changed, true);
    assert.equal(first.models, 1);

    const parsed = JSON.parse(fs.readFileSync(modelsPath, "utf8"));
    assert.ok(parsed.providers.openai, "sibling provider openai was lost");
    assert.ok(parsed.providers["tea-ai"]);
    assert.equal(Object.hasOwn(parsed.providers["tea-ai"], "apiKey"), false);

    // 2. Identical second sync is a no-op.
    const second = await syncTeaAIModelsJson({
      agentDir: dir,
      root: "http://127.0.0.1:3435",
      models: [model],
      authMode: { kind: "local-daemon" },
    });
    assert.equal(second.changed, false);

    // 3. Env mode writes "$TEA_AI_API_KEY" reference, never a secret value.
    await syncTeaAIModelsJson({
      agentDir: dir,
      root: "https://gw.example.com",
      models: [model],
      authMode: { kind: "env", envVar: "TEA_AI_API_KEY" },
    });
    const envParsed = JSON.parse(fs.readFileSync(modelsPath, "utf8"));
    assert.equal(envParsed.providers["tea-ai"].apiKey, "$TEA_AI_API_KEY");

    // 4. Stale proper-lockfile directory (>10s old) is recovered cleanly.
    const lockDir = `${modelsPath}.lock`;
    fs.mkdirSync(lockDir);
    const oldTime = new Date(Date.now() - 20_000);
    fs.utimesSync(lockDir, oldTime, oldTime);

    const removed = await removeTeaAIModelsJson(dir);
    assert.equal(removed.removed, true);
    const afterRemove = JSON.parse(fs.readFileSync(modelsPath, "utf8"));
    assert.ok(afterRemove.providers.openai);
    assert.equal(Object.hasOwn(afterRemove.providers, "tea-ai"), false);

    // 5. Symlinked models.json is refused.
    const target = path.join(dir, "real-target.json");
    fs.writeFileSync(target, "{}");
    const symDir = path.join(dir, "sym-agent");
    fs.mkdirSync(symDir);
    fs.symlinkSync(target, path.join(symDir, "models.json"));
    await assert.rejects(
      syncTeaAIModelsJson({
        agentDir: symDir,
        root: "http://127.0.0.1:3435",
        models: [model],
        authMode: { kind: "stored-credential" },
      }),
      /symbolic link/,
    );
  } finally {
    fs.rmSync(dir, { recursive: true, force: true });
  }
});

test("daemon client rejects non-loopback daemon.json, refuses redirects, and redacts bearer tokens in errors", async () => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-home-"));
  const srv = http.createServer((req, res) => {
    if (req.url === "/redirect") {
      res.writeHead(302, { Location: "http://evil.example.com/steal" });
      res.end();
      return;
    }
    if (req.url === "/oversized") {
      res.writeHead(200, { "Content-Type": "application/json", "Content-Length": String(MAX_HTTP_RESPONSE_BYTES + 10) });
      res.end();
      return;
    }
    res.writeHead(500, { "Content-Type": "text/plain" });
    res.end(`upstream failed for token ${req.headers.authorization}`);
  });
  await new Promise((resolve) => srv.listen(0, "127.0.0.1", resolve));
  const root = `http://127.0.0.1:${srv.address().port}`;
  try {
    assert.equal(normalizeRoot("http://user:pass@127.0.0.1:3435"), undefined);
    assert.equal(normalizeRoot("http://127.0.0.1:3435/v1/"), "http://127.0.0.1:3435");
    assert.equal(isLoopbackRoot("http://127.evil.com:3435"), false);
    assert.equal(isLoopbackRoot("http://127.0.0.1:3435"), true);
    assert.equal(isLoopbackRoot("http://[::1]:3435"), true);

    assert.equal(isOlderDaemonVersion("0.1.0", "0.2.0"), true);
    assert.equal(isOlderDaemonVersion("0.2.0", "0.2.0"), false);
    assert.equal(isOlderDaemonVersion("dev", "0.2.0"), false);

    // Non-loopback daemon.json must be rejected.
    fs.writeFileSync(path.join(home, "daemon.json"), JSON.stringify({ pid: 1, addr: "0.0.0.0:3435", token: "tok" }));
    assert.equal(readDaemonMeta(home), null);
    fs.writeFileSync(path.join(home, "daemon.json"), JSON.stringify({ pid: 1, addr: "127.evil.com:3435", token: "tok" }));
    assert.equal(readDaemonMeta(home), null);
    // Malformed daemon.json (numeric token / control chars) must be rejected.
    fs.writeFileSync(path.join(home, "daemon.json"), JSON.stringify({ pid: 1, addr: "127.0.0.1:3435", token: 12345 }));
    assert.equal(readDaemonMeta(home), null);
    fs.writeFileSync(path.join(home, "daemon.json"), JSON.stringify({ pid: 1, addr: "127.0.0.1:3435", token: "tok", version: "0.5.0" }));
    assert.equal(readDaemonMeta(home)?.version, "0.5.0");

    // Oversized HTTP response (> 4 MiB) must fail closed.
    await assert.rejects(requestGatewayJson("GET", `${root}/oversized`, "tea_sk_secret_token_xyz"), /exceeded/);

    // Redirect must fail closed.
    await assert.rejects(requestGatewayJson("GET", `${root}/redirect`, "tea_sk_secret_token_xyz"), /request failed/);

    // Error body containing bearer token must be redacted.
    await assert.rejects(
      requestGatewayJson("GET", `${root}/fail`, "tea_sk_secret_token_xyz"),
      (err) => {
        assert.match(err.message, /HTTP 500/);
        assert.doesNotMatch(err.message, /tea_sk_secret_token_xyz/);
        assert.match(err.message, /\[REDACTED\]/);
        return true;
      },
    );
  } finally {
    srv.close();
    fs.rmSync(home, { recursive: true, force: true });
  }
});

test("extension lifecycle: virtual-route footer, /ai commands, on-demand daemon spawn & upgrade, and no before_agent_start", async (t) => {
  if (process.platform === "win32") {
    t.skip("POSIX mock shell binary skipped on win32");
    return;
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-ext-"));
  const homeDir = path.join(tmp, "home");
  const agentDir = path.join(tmp, "agent");
  fs.mkdirSync(homeDir, { recursive: true });
  fs.mkdirSync(agentDir, { recursive: true });
  fs.writeFileSync(path.join(homeDir, "config.yaml"), "version: 1\n");

  const activeToken = "local-upgraded-bearer-token-999";
  let reloadCalls = 0;
  let cooldownCalls = 0;
  const srv = http.createServer((req, res) => {
    if (req.headers.authorization !== `Bearer ${activeToken}`) {
      res.writeHead(401, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ error: "unauthorized" }));
      return;
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    if (req.url === "/v1/models") {
      res.end(
        JSON.stringify({
          data: [
            { id: "deepseek/deepseek-chat", native_endpoints: ["/v1/chat/completions"], owned_by: "deepseek" },
            { id: "anthropic/claude-sonnet-4-6", native_endpoints: ["/v1/messages"], owned_by: "anthropic" },
          ],
        }),
      );
      return;
    }
    if (req.url === "/v1/tea-ai/status") {
      res.end(
        JSON.stringify({
          status: "ok",
          version: "0.5.0",
          mode: "local",
          providers_count: 2,
          groups_count: 1,
          cooldowns: [],
          in_flight: [],
          usage_24h: { requests: 12, input_tokens: 4000, output_tokens: 1000, cost_usd: 0.042 },
        }),
      );
      return;
    }
    if (req.url?.startsWith("/v1/tea-ai/usage")) {
      res.end(
        JSON.stringify({
          range: "24h",
          summary: { requests: 12, input_tokens: 4000, output_tokens: 1000, cost_usd: 0.042 },
          by_model: [{ provider: "deepseek", model: "deepseek-chat", requests: 12, cost_usd: 0.042 }],
        }),
      );
      return;
    }
    if (req.url === "/v1/tea-ai/me") {
      res.end(JSON.stringify({ key_id: "local", name: "local-daemon", role: "admin", in_flight: 0, used: { day: { tokens: 5000, usd: 0.042 } } }));
      return;
    }
    if (req.url === "/_internal/reload") {
      reloadCalls += 1;
      res.end(JSON.stringify({ reloaded: true }));
      return;
    }
    if (req.url === "/_internal/cooldown/reset") {
      cooldownCalls += 1;
      res.end(JSON.stringify({ cleared: 3 }));
      return;
    }
    res.end(JSON.stringify({}));
  });
  await new Promise((resolve) => srv.listen(0, "127.0.0.1", resolve));
  const addr = `127.0.0.1:${srv.address().port}`;

  // Mock binary writes old version on `daemon start`, then upgrades on `daemon restart`.
  const mockBin = path.join(tmp, "mock-tea-ai.sh");
  fs.writeFileSync(
    mockBin,
    `#!/bin/sh
if [ "$1" = "daemon" ] && [ "$2" = "start" ]; then
  printf '%s' '{"pid":42,"addr":"${addr}","token":"old-token","version":"0.4.0"}' > "$TEA_AI_HOME/daemon.json"
  exit 0
fi
if [ "$1" = "daemon" ] && [ "$2" = "restart" ]; then
  printf '%s' '{"pid":43,"addr":"${addr}","token":"${activeToken}","version":"0.5.0"}' > "$TEA_AI_HOME/daemon.json"
  exit 0
fi
exit 1
`,
    { mode: 0o755 },
  );

  try {
    const hooks = new Map();
    const commands = new Map();
    let registeredProvider = null;
    const pi = {
      events: { on: () => () => {} },
      on(ev, fn) { hooks.set(ev, fn); },
      registerCommand(name, opts) { commands.set(name, opts); },
      registerProvider(p) { registeredProvider = p; },
    };
    registerTeaAIExtension(pi, {
      env: {},
      homeDir,
      agentDir,
      binPath: mockBin,
      expectedVersion: "0.5.0",
      footer: "full",
      stdout: { columns: 120, on() {}, off() {} },
    });

    // Prompt-cache invariant: extension MUST NOT hook before_agent_start.
    assert.equal(hooks.has("before_agent_start"), false);
    assert.ok(registeredProvider);
    assert.ok(commands.has("ai"));
    assert.ok(buildAICompletions("st")?.some((c) => c.value === "status"));
    assert.deepEqual(
      buildAICompletions("footer c")?.map((c) => c.value),
      ["footer compact"],
    );

    // P1-1: /login tea-ai MUST refuse blank key (never copy daemon.json local token into auth.json or leak to other loopback port).
    await assert.rejects(
      registeredProvider.auth.apiKey.login({
        prompt: async ({ type }) => (type === "text" ? "http://127.0.0.1:8080" : ""),
        notify() {},
      }),
      /Client API key is required/,
    );

    // P1-3: check() and ensureLocalDaemon(..., false) MUST NOT trigger daemon restart even when daemon.json is stale.
    fs.writeFileSync(
      path.join(homeDir, "daemon.json"),
      JSON.stringify({ pid: 41, addr, token: "stale-tok-040", version: "0.4.0" }),
      { mode: 0o600 },
    );
    const passiveMeta = await ensureLocalDaemon(
      { homeDir, env: {}, binPath: mockBin, expectedVersion: "0.5.0", autoRestartOnVersionMismatch: true, upgradeAttempted: false, upgradeInFlight: null },
      false,
    );
    assert.equal(passiveMeta?.version, "0.4.0", "allowSpawn=false must not restart stale daemon");
    const chk = await registeredProvider.auth.apiKey.check({});
    assert.equal(chk.source, "local-daemon");
    assert.equal(readDaemonMeta(homeDir)?.version, "0.4.0", "check() must remain read-only");
    fs.unlinkSync(path.join(homeDir, "daemon.json"));

    // P1-2: resolveContextAuth with modelRegistry source="local-daemon" must keep local-daemon authMode (omitting apiKey in models.json)
    // and passive footer refresh must NOT call getProviderAuth when no stored credential exists.
    let registryAuthCalls = 0;
    const registryCtx = {
      hasUI: true,
      model: { provider: "tea-ai", id: "deepseek/deepseek-chat" },
      modelRegistry: {
        getProviderAuthStatus: () => ({ source: "local-daemon" }),
        getProviderAuth: async () => {
          registryAuthCalls += 1;
          return { auth: { apiKey: activeToken }, env: { TEA_AI_URL: `http://${addr}` }, source: "local-daemon" };
        },
        refresh: async () => {},
      },
      ui: { notify() {}, setStatus() {} },
    };
    await hooks.get("session_start")({}, registryCtx);
    assert.equal(registryAuthCalls, 0, "passive footer refresh must not invoke getProviderAuth for non-stored local-daemon");
    await commands.get("ai").handler("sync", registryCtx);
    const regSynced = JSON.parse(fs.readFileSync(path.join(agentDir, "models.json"), "utf8"));
    assert.equal(Object.hasOwn(regSynced.providers["tea-ai"], "apiKey"), false, "local-daemon /ai sync must omit apiKey instead of writing $TEA_AI_API_KEY");

    // P1-1 + refreshModels: explicit /login tea-ai works and stages models cleanly for refreshModels.
    const loginRes = await registeredProvider.auth.apiKey.login({
      prompt: async ({ type }) => (type === "text" ? `http://${addr}` : activeToken),
      notify() {},
    });
    assert.equal(loginRes.key, activeToken);
    let publishedCount = 0;
    await registeredProvider.refreshModels({
      credential: loginRes,
      allowNetwork: true,
      signal: new AbortController().signal,
      publish: async ({ update, persist }) => {
        update();
        publishedCount = persist?.models.length ?? 0;
      },
    });
    assert.equal(publishedCount, 2);
    assert.equal(registeredProvider.getModels().length, 2);

    // Clear models.json so subsequent tests verify fresh sync & on-demand spawn/upgrade from clean slate.
    fs.unlinkSync(path.join(agentDir, "models.json"));
    if (fs.existsSync(path.join(homeDir, "daemon.json"))) fs.unlinkSync(path.join(homeDir, "daemon.json"));

    const notes = [];
    const statuses = [];
    const virtualCtx = {
      hasUI: true,
      model: { provider: "tea", id: "auto", api: "pi-virtual" },
      sessionManager: {
        getBranch: () => [
          {
            type: "custom",
            customType: "pi.virtual-model-state",
            data: { provider: "tea", modelId: "auto", state: { modelRef: "tea-ai/deepseek/deepseek-chat" } },
          },
        ],
      },
      ui: {
        notify: (msg, level) => notes.push({ msg, level }),
        setStatus: (_k, text) => statuses.push(text),
      },
    };
    assert.deepEqual(resolveActiveTeaAIModel(virtualCtx), {
      modelId: "deepseek/deepseek-chat",
      viaRoute: "auto",
    });

    // Running `/ai status` spawns daemon (0.4.0) then automatically upgrades via `daemon restart` (0.5.0).
    const aiCmd = commands.get("ai");
    await aiCmd.handler("status", virtualCtx);
    assert.match(notes.at(-1).msg, /tea-ai 0\.5\.0/);
    assert.match(notes.at(-1).msg, /\$0\.0420/);

    await aiCmd.handler("models", virtualCtx);
    assert.match(notes.at(-1).msg, /2 models/);

    await aiCmd.handler("sync", virtualCtx);
    assert.match(notes.at(-1).msg, /Synced 2 models/);
    const syncedRaw = fs.readFileSync(path.join(agentDir, "models.json"), "utf8");
    assert.doesNotMatch(syncedRaw, new RegExp(activeToken));

    await aiCmd.handler("reload", virtualCtx);
    assert.equal(reloadCalls, 1);

    await aiCmd.handler("cooldown reset deepseek", virtualCtx);
    assert.equal(cooldownCalls, 1);
    assert.match(notes.at(-1).msg, /Cleared 3/);

    await aiCmd.handler("usage 24h", virtualCtx);
    assert.match(notes.at(-1).msg, /12 req/);

    await aiCmd.handler("me", virtualCtx);
    assert.match(notes.at(-1).msg, /local-daemon/);

    // Footer renders compact/wide telemetry when active model resolves via tea/auto -> tea-ai/*,
    // and clears silently when switching to a non-tea-ai model.
    await hooks.get("session_start")({}, virtualCtx);
    assert.match(statuses.at(-1) ?? "", /tea-ai \(auto\) \$0\.0420/);

    const otherCtx = { ...virtualCtx, model: { provider: "openai", id: "gpt-5" } };
    await hooks.get("model_select")({}, otherCtx);
    assert.equal(statuses.at(-1), undefined);

    hooks.get("session_shutdown")({}, virtualCtx);
  } finally {
    srv.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("footer ignores stale telemetry response after switching to a non-tea-ai model", async () => {
  let releaseFetch;
  const fetchBlocked = new Promise((r) => { releaseFetch = r; });
  const statuses = [];
  const homeDir = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-footer-race-"));
  fs.writeFileSync(path.join(homeDir, "daemon.json"), JSON.stringify({ pid: 1, addr: "127.0.0.1:3435", token: "tok-race", version: "0.5.0" }));
  try {
    const hooks = new Map();
    const pi = {
      on(ev, fn) { hooks.set(ev, fn); },
      registerCommand() {},
      registerProvider() {},
    };
    registerTeaAIExtension(pi, {
      env: {},
      homeDir,
      footer: "full",
      stdout: { columns: 120, on() {}, off() {} },
      fetchImpl: async () => {
        await fetchBlocked;
        return new Response(JSON.stringify({ status: "ok", usage_24h: { requests: 9, cost_usd: 0.1 } }), { status: 200 });
      },
    });
    const teaCtx = { hasUI: true, model: { provider: "tea-ai", id: "deepseek/deepseek-chat" }, ui: { setStatus: (_k, t) => statuses.push(t) } };
    const otherCtx = { hasUI: true, model: { provider: "openai", id: "gpt-5" }, ui: { setStatus: (_k, t) => statuses.push(t) } };
    const p1 = hooks.get("session_start")({}, teaCtx);
    await hooks.get("model_select")({}, otherCtx);
    releaseFetch();
    await p1;
    assert.equal(statuses.at(-1), undefined, "stale telemetry overwrote cleared footer after switching model");
  } finally {
    fs.rmSync(homeDir, { recursive: true, force: true });
  }
});

test("remote /ai reload and /ai cooldown reset refuse tea_sk_* without hitting /_internal/* and honor TEA_AI_MANAGEMENT_SECRET", async () => {
  const seen = [];
  const fetchImpl = async (url, init) => {
    seen.push({ url: String(url), auth: init?.headers?.Authorization ?? "" });
    return new Response(JSON.stringify({ reloaded: true, cleared: 2 }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  };
  const registerWithEnv = (env) => {
    const commands = new Map();
    const pi = {
      on() {},
      registerCommand(name, opts) { commands.set(name, opts); },
      registerProvider() {},
    };
    registerTeaAIExtension(pi, { env, fetchImpl });
    return commands.get("ai");
  };

  // 1. Remote client key (whether tea_sk_* or custom string) without TEA_AI_MANAGEMENT_SECRET makes ZERO requests to /_internal/*.
  const notes1 = [];
  const ctx1 = {
    ui: { notify: (msg, level) => notes1.push({ msg, level }) },
  };
  const cmdNoMgmt = registerWithEnv({
    TEA_AI_URL: "https://gw.example.com",
    TEA_AI_API_KEY: "custom_remote_client_token",
  });
  await cmdNoMgmt.handler("reload", ctx1);
  await cmdNoMgmt.handler("cooldown reset cpa", ctx1);
  assert.equal(seen.length, 0, "remote client key must not hit /_internal/* and risk IP ban");
  assert.match(notes1[0].msg, /TEA_AI_MANAGEMENT_SECRET/);
  assert.match(notes1[1].msg, /TEA_AI_MANAGEMENT_SECRET/);

  // 2. When TEA_AI_MANAGEMENT_SECRET is provided in env, /ai reload and /ai cooldown reset use it.
  const notes2 = [];
  const ctx2 = {
    ui: { notify: (msg, level) => notes2.push({ msg, level }) },
  };
  const cmdWithMgmt = registerWithEnv({
    TEA_AI_URL: "https://gw.example.com",
    TEA_AI_API_KEY: "tea_sk_remote_user_key",
    TEA_AI_MANAGEMENT_SECRET: "mgmt-remote-secret-xyz",
  });
  await cmdWithMgmt.handler("reload", ctx2);
  await cmdWithMgmt.handler("cooldown reset cpa", ctx2);
  assert.equal(seen.length, 2);
  assert.equal(seen[0].auth, "Bearer mgmt-remote-secret-xyz");
  assert.equal(seen[1].auth, "Bearer mgmt-remote-secret-xyz");
  assert.match(notes2[0].msg, /reload ok/);
  assert.match(notes2[1].msg, /Cleared 2/);
});

test("Batch 3 extension: footer cross-session/shutdown clear, stale daemon.json auto-respawn, JSONC trailing commas, and 24h cache tokens", async (t) => {
  // P1-24: beginSession forces setStatus(undefined) even when lastWritten was already undefined, and shutdown clears active status.
  const calls1 = [];
  const calls2 = [];
  const ctx1 = { hasUI: true, model: { provider: "tea-ai", id: "openai/gpt-5" }, ui: { setStatus: (k, v) => calls1.push([k, v]) } };
  const ctx2 = { hasUI: true, model: { provider: "openai", id: "gpt-5" }, ui: { setStatus: (k, v) => calls2.push([k, v]) } };
  const fc = new TeaAIFooterController({
    stdout: { columns: 120, on() {}, off() {} },
    now: () => 1000,
    getFooterMode: () => "compact",
    resolveContextAuth: async () => null,
  });
  fc.beginSession(ctx1);
  assert.deepEqual(calls1, [["tea-ai", undefined]], "beginSession must force-clear status on new session");
  fc.beginSession(ctx2);
  assert.deepEqual(calls2, [["tea-ai", undefined]], "second beginSession must also force-clear status even when lastWritten was undefined");
  fc.shutdown();
  assert.equal(calls2.length, 2, "shutdown must explicitly clear status on live ctx");
  assert.deepEqual(calls2.at(-1), ["tea-ai", undefined]);

  // P2-8: parseJsonc supports trailing commas while preserving strings containing ',}' or ',]' and rejecting malformed '[,]'/'{,}'.
  const parsed = parseJsonc(`{
    // comment
    "a": [1, 2, ],
    "s": "keep, } and , ] inside strings",
  }`);
  assert.deepEqual(parsed, { a: [1, 2], s: "keep, } and , ] inside strings" });
  assert.throws(() => parseJsonc("[,]"), SyntaxError);
  assert.throws(() => parseJsonc("{,}"), SyntaxError);

  // P2-8: /ai status includes cache_read_tokens and cache_write_tokens in 24h token total.
  const statusNotes = [];
  const cmds = new Map();
  registerTeaAIExtension(
    { on() {}, registerCommand(n, o) { cmds.set(n, o); }, registerProvider() {} },
    {
      env: { TEA_AI_URL: "http://127.0.0.1:3435", TEA_AI_API_KEY: "tea_sk_test" },
      fetchImpl: async () =>
        new Response(
          JSON.stringify({
            status: "ok",
            version: "0.5.0",
            mode: "local",
            providers_count: 1,
            groups_count: 0,
            cooldowns: [],
            in_flight: [],
            usage_24h: { requests: 2, input_tokens: 1000, output_tokens: 500, cache_read_tokens: 3000, cache_write_tokens: 500, cost_usd: 0.05 },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
    },
  );
  await cmds.get("ai").handler("status", { ui: { notify: (msg) => statusNotes.push(msg) } });
  assert.match(statusNotes[0] ?? "", /5\.0k tok/, "24h usage must include cache_read + cache_write tokens");

  // P1-25: stale daemon.json pointing to dead port triggers automatic daemon start respawn.
  if (process.platform === "win32") {
    t.skip("POSIX mock binary skipped on win32");
    return;
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-stale-meta-"));
  const homeDir = path.join(tmp, "home");
  fs.mkdirSync(homeDir, { recursive: true });
  fs.writeFileSync(path.join(homeDir, "config.yaml"), "version: 1\n");
  // Pick a closed ephemeral loopback port.
  const deadSrv = http.createServer();
  await new Promise((r) => deadSrv.listen(0, "127.0.0.1", r));
  const deadPort = deadSrv.address().port;
  await new Promise((r) => deadSrv.close(r));
  fs.writeFileSync(
    path.join(homeDir, "daemon.json"),
    JSON.stringify({ pid: 999999, addr: `127.0.0.1:${deadPort}`, token: "dead-tok", version: "0.5.0" }),
    { mode: 0o600 },
  );
  const mockBin = path.join(tmp, "mock-respawn.sh");
  fs.writeFileSync(
    mockBin,
    `#!/bin/sh
if [ "$1" = "daemon" ] && [ "$2" = "start" ]; then
  printf '%s' '{"pid":555,"addr":"127.0.0.1:45555","token":"fresh-tok","version":"0.5.0"}' > "$TEA_AI_HOME/daemon.json"
  exit 0
fi
exit 1
`,
    { mode: 0o755 },
  );
  try {
    const meta = await ensureLocalDaemon(
      {
        homeDir,
        env: {},
        binPath: mockBin,
        expectedVersion: "0.5.0",
        autoRestartOnVersionMismatch: false,
        upgradeAttempted: false,
        upgradeInFlight: null,
      },
      true,
    );
    assert.equal(meta?.token, "fresh-tok", "stale dead daemon.json must trigger daemon start respawn");

    // P1-1: failed daemon start must return null instead of handing back stale dead daemon.json.
    fs.writeFileSync(
      path.join(homeDir, "daemon.json"),
      JSON.stringify({ pid: 999999, addr: `127.0.0.1:${deadPort}`, token: "dead-tok-2", version: "0.4.0" }),
      { mode: 0o600 },
    );
    const failBin = path.join(tmp, "mock-fail.sh");
    fs.writeFileSync(failBin, "#!/bin/sh\nexit 1\n", { mode: 0o755 });
    const failedMeta = await ensureLocalDaemon(
      {
        homeDir,
        env: {},
        binPath: failBin,
        expectedVersion: "0.5.0",
        autoRestartOnVersionMismatch: true,
        upgradeAttempted: false,
        upgradeInFlight: null,
      },
      true,
    );
    assert.equal(failedMeta, null, "failed daemon start must return null rather than stale dead daemon.json");

    // P1-2: concurrent ensureLocalDaemon awaits active upgradeInFlight instead of spawning competing daemon start.
    let spawnCalled = false;
    let finishUpgrade;
    const upgradePromise = new Promise((r) => { finishUpgrade = r; });
    const racingState = {
      homeDir,
      env: {},
      binPath: failBin,
      expectedVersion: "0.5.0",
      autoRestartOnVersionMismatch: true,
      fetchImpl: async () => { spawnCalled = true; throw new Error("should not probe during upgradeInFlight"); },
      upgradeAttempted: true,
      upgradeInFlight: upgradePromise,
    };
    const waiting = ensureLocalDaemon(racingState, true);
    const upgradedMeta = { pid: 777, addr: "127.0.0.1:47777", token: "upgraded-tok", version: "0.5.0" };
    finishUpgrade(upgradedMeta);
    assert.deepEqual(await waiting, upgradedMeta, "concurrent ensureLocalDaemon must await upgradeInFlight");
    assert.equal(spawnCalled, false);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("Batch 3 Web UI app.js runtime behavior: cooldown until, connGen abort, saveConfig tea_sk guard, safe_mode, cache tokens, and SSE reconnect", async () => {
  const renderPath = path.resolve(import.meta.dirname, "../../internal/webui/assets/render.js");
  const appPath = path.resolve(import.meta.dirname, "../../internal/webui/assets/app.js");
  const renderCode = fs.readFileSync(renderPath, "utf8");
  const code = fs.readFileSync(appPath, "utf8");

  const makeEl = (id) => {
    const classes = new Set();
    const listeners = {};
    const children = [];
    return {
      id,
      value: id === "usage-range" ? "24h" : "",
      textContent: "",
      disabled: false,
      className: "",
      children,
      classList: {
        toggle: (c, on) => (on ? classes.add(c) : classes.delete(c)),
        add: (c) => classes.add(c),
        remove: (c) => classes.delete(c),
        has: (c) => classes.has(c),
      },
      appendChild: (child) => children.push(child),
      prepend: (child) => children.unshift(child),
      removeChild: (child) => {
        const i = children.indexOf(child);
        if (i >= 0) children.splice(i, 1);
      },
      get lastChild() {
        return children[children.length - 1];
      },
      addEventListener: (ev, fn) => { listeners[ev] = fn; },
      _fire: (ev, arg) => listeners[ev]?.(arg ?? { preventDefault() {} }),
    };
  };

  const dom = new Map();
  for (const id of [
    "banner", "badge-version", "badge-mode", "badge-safe", "stat-pg", "stat-req", "stat-tok", "stat-usd", "stat-live",
    "cooldown-list", "usage-rows", "event-list", "sse-state", "usage-range", "config-etag", "config-editor",
    "token-input", "auth-form", "btn-disconnect", "btn-reload", "btn-reset-cd", "btn-config-load", "btn-config-save",
  ]) {
    dom.set(id, makeEl(id));
  }

  const fetchCalls = [];
  const timers = [];
  let sseAttempt = 0;
  let pendingUsageResolve = null;

  const mockFetch = async (url, init = {}) => {
    fetchCalls.push({ url: String(url), method: init.method ?? "GET", headers: init.headers ?? {}, signal: init.signal });
    if (String(url) === "/v1/tea-ai/status" && init.headers?.Authorization === "Bearer mgmt-safe-secret") {
      return new Response("", { status: 401 });
    }
    if (String(url) === "/_internal/health") {
      return new Response(JSON.stringify({ status: "ok", version: "0.9.0", safe_mode: true }), { status: 200 });
    }
    if (String(url) === "/_internal/config" && (init.method ?? "GET") === "PUT") {
      return new Response(JSON.stringify({ reloaded: true }), { status: 200, headers: { ETag: '"etag-2"' } });
    }
    if (String(url) === "/_internal/config" && (init.method ?? "GET") === "GET") {
      return new Response("version: 1\n", { status: 200, headers: { ETag: '"etag-1"' } });
    }
    if (String(url) === "/v1/tea-ai/status") {
      return new Response(
        JSON.stringify({
          version: "0.9.0",
          mode: "local",
          safe_mode: false,
          providers_count: 1,
          groups_count: 1,
          cooldowns: [{ provider: "oa", key_id: "k1", model: "gpt-5", reason: "rate_limited", until: new Date(Date.now() + 45_000).toISOString() }],
          in_flight: [],
          usage_24h: { requests: 3, input_tokens: 1000, output_tokens: 500, cache_read_tokens: 2000, cache_write_tokens: 500, cost_usd: 0.1234 },
        }),
        { status: 200 },
      );
    }
    if (String(url).startsWith("/v1/tea-ai/usage")) {
      return await new Promise((resolve) => {
        pendingUsageResolve = () =>
          resolve(new Response(JSON.stringify({ by_model: [{ provider: "oa", model: "gpt-5", requests: 3, total_tokens: 4000, cost_usd: 0.1234 }] }), { status: 200 }));
      });
    }
    if (String(url) === "/v1/tea-ai/events") {
      sseAttempt += 1;
      const enc = new TextEncoder();
      const body = new ReadableStream({
        start(controller) {
          if (sseAttempt === 1) {
            // Deliberately split \r\n\r\n across two chunks to test cross-chunk CRLF boundary normalization.
            controller.enqueue(enc.encode("id: 42\r\nevent: request_done\r\ndata: {\"provider\":\"oa\",\"model\":\"gpt-5\",\"status_code\":200}\r\n\r"));
            controller.enqueue(enc.encode("\n"));
          }
          controller.close();
        },
      });
      return new Response(body, { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }
    return new Response("{}", { status: 200 });
  };

  const sandbox = {
    document: { getElementById: (id) => dom.get(id), createElement: (tag) => makeEl(tag) },
    fetch: mockFetch,
    AbortController,
    TextDecoder,
    Date,
    Number,
    Math,
    Boolean,
    String,
    Array,
    Object,
    JSON,
    encodeURIComponent,
    setTimeout: (fn, ms) => {
      const entry = { fn, ms, cleared: false };
      timers.push(entry);
      return entry;
    },
    clearTimeout: (entry) => { if (entry) entry.cleared = true; },
  };
  vm.createContext(sandbox);
  vm.runInContext(renderCode, sandbox);
  vm.runInContext(code, sandbox);

  // 1. Connect local token: verifies cooldown until (>0s), 24h cache token sum (4.0k), CRLF SSE parsing, and reconnect with Last-Event-ID.
  dom.get("token-input").value = "local-admin-tok";
  dom.get("auth-form")._fire("submit");
  await new Promise((r) => setTimeout(r, 20));
  assert.match(dom.get("cooldown-list").children[0]?.textContent ?? "", /\((?:4[0-9]|50)s\)/, "cooldown must render real seconds from item.until");
  assert.equal(dom.get("stat-tok").textContent, "4.0k", "24h usage must include cache_read + cache_write tokens");

  // Pending usage fetch must be ignored after disconnect() (connGen + AbortController).
  const usageCall = fetchCalls.find((c) => c.url.startsWith("/v1/tea-ai/usage"));
  assert.ok(usageCall?.signal, "apiFetch must bind session AbortSignal");
  dom.get("btn-disconnect")._fire("click");
  assert.equal(usageCall.signal.aborted, true, "disconnect() must abort in-flight session fetches");
  pendingUsageResolve?.();
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(dom.get("usage-rows").children.length, 0, "stale usage response mutated DOM after disconnect");

  // 2. Reconnect local token and verify SSE CRLF frame parsed + backoff reconnect preserves Last-Event-ID.
  pendingUsageResolve = null;
  dom.get("token-input").value = "local-admin-tok";
  dom.get("auth-form")._fire("submit");
  await new Promise((r) => setTimeout(r, 10));
  pendingUsageResolve?.();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(dom.get("event-list").children.length, 1, "CRLF SSE event frame must be parsed");
  const retryTimer = timers.find((tm) => !tm.cleared);
  assert.ok(retryTimer, "closed SSE stream must schedule exponential backoff reconnect");
  retryTimer.fn();
  await new Promise((r) => setTimeout(r, 20));
  const reconnectCall = fetchCalls.filter((c) => c.url === "/v1/tea-ai/events").at(-1);
  assert.equal(reconnectCall?.headers["Last-Event-ID"], "42", "SSE reconnect must send Last-Event-ID");

  // 3. saveConfig() must refuse tea_sk_* without sending PUT /_internal/config.
  const putCountBefore = fetchCalls.filter((c) => c.method === "PUT").length;
  vm.runInContext(`authToken = "tea_sk_client_123"; currentETag = '"etag-1"'; saveConfig();`, sandbox);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(fetchCalls.filter((c) => c.method === "PUT").length, putCountBefore, "saveConfig must never PUT /_internal/config with tea_sk_*");

  // 3b. Successful PUT /_internal/config updates ETag, keeps banner, and calls refreshAll({ keepBanner: true }).
  const statusCountBeforeSave = fetchCalls.filter((c) => c.url === "/v1/tea-ai/status").length;
  vm.runInContext(`authToken = "local-admin-tok"; currentETag = '"etag-1"'; saveConfig();`, sandbox);
  await new Promise((r) => setTimeout(r, 10));
  pendingUsageResolve?.();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(dom.get("config-etag").textContent, 'etag: "etag-1"', "refreshAll reloads canonical config ETag");
  assert.equal(dom.get("banner").textContent, "config.yaml saved and reloaded.", "refreshAll({ keepBanner: true }) must preserve save banner");
  assert.ok(fetchCalls.filter((c) => c.url === "/v1/tea-ai/status").length > statusCountBeforeSave, "saveConfig must refresh status after PUT");

  // 4. Management secret in safe_mode shows #badge-safe and disables mutations while keeping load enabled.
  dom.get("token-input").value = "mgmt-safe-secret";
  dom.get("auth-form")._fire("submit");
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(dom.get("badge-safe").classList.has("hidden"), false, "management safe_mode must show #badge-safe");
  assert.equal(dom.get("btn-config-save").disabled, true, "safe_mode must disable save button");
  assert.equal(dom.get("btn-reload").disabled, true, "safe_mode must disable reload button");
  assert.equal(dom.get("btn-config-load").disabled, false, "safe_mode must keep read-only config load enabled");
});

test("isLoopbackRoot accepts full IPv4-mapped loopback range and rejects non-loopback", () => {
  assert.equal(isLoopbackRoot("http://[::ffff:127.0.0.1]:3435"), true);
  assert.equal(isLoopbackRoot("http://[::ffff:127.0.0.2]:3435"), true);
  assert.equal(isLoopbackRoot("http://[::ffff:192.0.2.1]:3435"), false);
});

test("isGatewayInitialized recognizes external TEA_AI_CONFIG path outside empty homeDir", () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "tea-ai-cfg-env-"));
  const emptyHome = path.join(tmp, "empty-home");
  const extCfg = path.join(tmp, "custom-config.yaml");
  fs.mkdirSync(emptyHome, { recursive: true });
  fs.writeFileSync(extCfg, "version: 1\n", { mode: 0o600 });
  try {
    assert.equal(isGatewayInitialized(emptyHome, {}), false);
    assert.equal(isGatewayInitialized(emptyHome, { TEA_AI_CONFIG: path.join(tmp, "missing.yaml") }), false);
    assert.equal(isGatewayInitialized(emptyHome, { TEA_AI_CONFIG: extCfg }), true);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});
