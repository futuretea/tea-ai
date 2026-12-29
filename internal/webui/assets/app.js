"use strict";

// Keep auth token strictly in memory (never browser storage, cookies, or query strings).
let authToken = "";
let currentETag = "";
let connGen = 0;
let connAbort = null;
let sseAbort = null;
let sseRetryTimer = null;
let sseBackoffMs = 1000;
let sseGen = 0;
let lastEventId = "";

const MAX_SSE_BUFFER_CHARS = 1024 * 1024;
const MAX_SSE_BACKOFF_MS = 30000;

const isLiveConn = (c) => c === connGen;
const isLiveSSE = (c, g) => c === connGen && g === sseGen;

async function apiFetch(path, opts) {
  const headers = Object.assign({ Accept: "application/json" }, (opts && opts.headers) || {});
  if (authToken) headers.Authorization = "Bearer " + authToken;
  const init = Object.assign({}, opts, { headers });
  if (!init.signal && connAbort) init.signal = connAbort.signal;
  return fetch(path, init);
}

function parseSSEFrame(frame) {
  let evType = "message";
  const dataLines = [];
  for (const line of frame.split("\n")) {
    if (line.startsWith("id:")) lastEventId = line.slice(3).trim();
    else if (line.startsWith("event:")) evType = line.slice(6).trim();
    else if (line.startsWith("data:")) dataLines.push(line.slice(5).trim());
  }
  if (dataLines.length === 0) return;
  try {
    const parsed = JSON.parse(dataLines.join("\n"));
    if (evType === "snapshot") renderStatus(parsed, authToken);
    else appendEventRow(evType, parsed);
  } catch {
    return;
  }
}

async function pumpSSEStream(reader, myConn, myGen) {
  const dec = new TextDecoder();
  let buf = "";
  let discarding = false;
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done || !isLiveSSE(myConn, myGen)) break;
      const text = dec.decode(chunk.value, { stream: true });
      if (buf.endsWith("\r") && text.startsWith("\n")) buf = buf.slice(0, -1);
      buf += text.replace(/\r\n/g, "\n");
      let idx = buf.indexOf("\n\n");
      while (idx >= 0) {
        if (!discarding) parseSSEFrame(buf.slice(0, idx));
        discarding = false;
        buf = buf.slice(idx + 2);
        idx = buf.indexOf("\n\n");
      }
      if (buf.length > MAX_SSE_BUFFER_CHARS) {
        discarding = true;
        buf = buf.slice(-2);
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

function scheduleSSEReconnect(myConn, myGen) {
  if (!isLiveSSE(myConn, myGen) || !authToken) return;
  const delay = sseBackoffMs;
  sseBackoffMs = Math.min(MAX_SSE_BACKOFF_MS, sseBackoffMs * 2);
  el("sse-state").textContent = "reconnecting (" + String(Math.round(delay / 1000)) + "s)";
  sseRetryTimer = setTimeout(() => {
    sseRetryTimer = null;
    if (isLiveSSE(myConn, myGen) && authToken) void startEvents(true);
  }, delay);
}

async function handleEventsResponse(res, myConn, myGen) {
  if (!res.ok || !res.body) {
    el("sse-state").textContent = "HTTP " + String(res.status);
    if (res.status >= 500) scheduleSSEReconnect(myConn, myGen);
    return;
  }
  sseBackoffMs = 1000;
  el("sse-state").textContent = "live";
  await pumpSSEStream(res.body.getReader(), myConn, myGen);
  scheduleSSEReconnect(myConn, myGen);
}

async function startEvents(isRetry) {
  stopEvents();
  if (!authToken) return;
  if (!isRetry) sseBackoffMs = 1000;
  const myConn = connGen;
  const myGen = ++sseGen;
  sseAbort = new AbortController();
  const headers = { Accept: "text/event-stream" };
  if (lastEventId) headers["Last-Event-ID"] = lastEventId;
  el("sse-state").textContent = "connecting";
  try {
    const res = await apiFetch("/v1/tea-ai/events", { headers, signal: sseAbort.signal });
    if (!isLiveSSE(myConn, myGen)) return;
    await handleEventsResponse(res, myConn, myGen);
  } catch {
    scheduleSSEReconnect(myConn, myGen);
  }
}

function stopEvents() {
  sseGen += 1;
  if (sseRetryTimer) {
    clearTimeout(sseRetryTimer);
    sseRetryTimer = null;
  }
  if (sseAbort) sseAbort.abort();
  sseAbort = null;
  el("sse-state").textContent = "idle";
}

async function loadUsage() {
  if (!authToken) return;
  const myConn = connGen;
  try {
    const res = await apiFetch("/v1/tea-ai/usage?range=" + encodeURIComponent(el("usage-range").value || "24h"));
    if (!isLiveConn(myConn) || !res.ok) return;
    const data = await res.json();
    if (isLiveConn(myConn)) renderUsageTable(data);
  } catch {
    if (isLiveConn(myConn)) showBanner("Failed to load usage summary (network error).", "error");
  }
}

async function loadConfig() {
  if (!authToken || authToken.startsWith("tea_sk_")) {
    el("config-etag").textContent = "etag: management token required";
    return;
  }
  const myConn = connGen;
  try {
    const res = await apiFetch("/_internal/config", { headers: { Accept: "application/yaml" } });
    if (!isLiveConn(myConn)) return;
    if (!res.ok) {
      el("config-etag").textContent = "etag: unavailable (" + String(res.status) + ")";
      return;
    }
    const text = await res.text();
    if (!isLiveConn(myConn)) return;
    currentETag = res.headers.get("ETag") || "";
    el("config-etag").textContent = "etag: " + (currentETag || "-");
    el("config-editor").value = text;
  } catch {
    if (isLiveConn(myConn)) el("config-etag").textContent = "etag: network error";
  }
}

function validateConfigSaveReady() {
  if (!authToken || authToken.startsWith("tea_sk_")) {
    showBanner("Management token is required to save config.yaml.", "error");
    return false;
  }
  if (!currentETag) {
    showBanner("Load config.yaml first to acquire an ETag.", "error");
    return false;
  }
  return true;
}

async function applySaveConfigResponse(res, myConn) {
  if (res.status === 412) {
    showBanner("Conflict (412): config.yaml changed concurrently. Click Refresh and retry.", "error");
    return;
  }
  if (!res.ok) {
    const errText = await res.text();
    if (isLiveConn(myConn)) showBanner("Save failed (" + String(res.status) + "): " + errText, "error");
    return;
  }
  currentETag = res.headers.get("ETag") || currentETag;
  el("config-etag").textContent = "etag: " + currentETag;
  showBanner("config.yaml saved and reloaded.", "ok");
  await refreshAll({ keepBanner: true });
}

async function saveConfig() {
  if (!validateConfigSaveReady()) return;
  const myConn = connGen;
  try {
    const res = await apiFetch("/_internal/config", {
      method: "PUT",
      headers: { "Content-Type": "application/yaml", "If-Match": currentETag },
      body: el("config-editor").value,
    });
    if (isLiveConn(myConn)) await applySaveConfigResponse(res, myConn);
  } catch {
    if (isLiveConn(myConn)) showBanner("Save failed (network error).", "error");
  }
}

async function connectClientKey(myConn) {
  // Never call /_internal/* with a tea_sk_* client key to avoid management IP ban.
  setManagementControlsEnabled(false, false);
  el("config-etag").textContent = "etag: management token required";
  const meRes = await apiFetch("/v1/tea-ai/me");
  if (!isLiveConn(myConn)) return;
  if (!meRes.ok) {
    showBanner("Client key authentication failed (HTTP " + String(meRes.status) + ").", "error");
    return;
  }
  const me = await meRes.json();
  if (!isLiveConn(myConn)) return;
  if (me.role === "admin" || me.role === "readonly") {
    const stRes = await apiFetch("/v1/tea-ai/status");
    if (isLiveConn(myConn) && stRes.ok) {
      const st = await stRes.json();
      if (isLiveConn(myConn)) renderStatus(st, authToken);
    }
    await loadUsage();
    if (isLiveConn(myConn)) void startEvents(false);
    return;
  }
  renderUserSummary(me);
  await loadUsage();
}

async function connectManagementSecret(myConn, keepBanner) {
  const hRes = await apiFetch("/_internal/health");
  if (!isLiveConn(myConn)) return;
  if (!hRes.ok) {
    showBanner("Authentication failed (HTTP " + String(hRes.status) + ").", "error");
    return;
  }
  const health = await hRes.json();
  if (!isLiveConn(myConn)) return;
  const safe = Boolean(health.safe_mode);
  el("badge-version").textContent = "v" + (health.version || "?");
  el("badge-mode").textContent = "management";
  el("badge-safe").classList.toggle("hidden", !safe);
  setManagementControlsEnabled(true, safe);
  await loadConfig();
  if (!isLiveConn(myConn) || keepBanner) return;
  const msg = safe
    ? "Connected in safe_mode (read-only config view; mutations disabled)."
    : "Connected with management secret (config and daemon controls enabled).";
  showBanner(msg, "ok");
}

async function connectWithToken(myConn, keepBanner) {
  if (authToken.startsWith("tea_sk_")) {
    await connectClientKey(myConn);
    return;
  }
  const stRes = await apiFetch("/v1/tea-ai/status");
  if (!isLiveConn(myConn)) return;
  if (stRes.ok) {
    const st = await stRes.json();
    if (!isLiveConn(myConn)) return;
    renderStatus(st, authToken);
    await Promise.all([loadUsage(), loadConfig()]);
    if (isLiveConn(myConn)) void startEvents(false);
    return;
  }
  if (stRes.status === 401) {
    await connectManagementSecret(myConn, keepBanner);
    return;
  }
  showBanner("Authentication failed (HTTP " + String(stRes.status) + ").", "error");
}

async function refreshAll(opts) {
  const keepBanner = Boolean(opts && opts.keepBanner);
  if (!keepBanner) clearBanner();
  const myConn = connGen;
  try {
    await connectWithToken(myConn, keepBanner);
  } catch {
    if (isLiveConn(myConn)) showBanner("Connection failed (network error).", "error");
  }
}

async function postInternal(path, label) {
  if (!authToken || authToken.startsWith("tea_sk_")) return;
  const myConn = connGen;
  try {
    const res = await apiFetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
    if (!isLiveConn(myConn)) return;
    if (!res.ok) {
      showBanner(label + " failed (HTTP " + String(res.status) + ").", "error");
      return;
    }
    showBanner(label + " succeeded.", "ok");
    await refreshAll({ keepBanner: true });
  } catch {
    if (isLiveConn(myConn)) showBanner(label + " failed (network error).", "error");
  }
}

function disconnect() {
  connGen += 1;
  if (connAbort) connAbort.abort();
  connAbort = null;
  stopEvents();
  authToken = "";
  currentETag = "";
  lastEventId = "";
  sseBackoffMs = 1000;
  el("token-input").value = "";
  el("badge-version").textContent = "disconnected";
  el("badge-mode").textContent = "-";
  el("badge-safe").classList.add("hidden");
  for (const id of ["stat-pg", "stat-req", "stat-tok", "stat-usd", "stat-live"]) el(id).textContent = "-";
  el("cooldown-list").textContent = "Connect to view active cooldowns.";
  el("usage-rows").textContent = "";
  el("event-list").textContent = "";
  el("config-editor").value = "";
  el("config-etag").textContent = "etag: -";
  setManagementControlsEnabled(true, false);
  clearBanner();
}

el("auth-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const nextToken = el("token-input").value.trim();
  disconnect();
  authToken = nextToken;
  if (authToken) {
    connAbort = new AbortController();
    void refreshAll();
  }
});
el("btn-disconnect").addEventListener("click", disconnect);
el("btn-reload").addEventListener("click", () => void postInternal("/_internal/reload", "Config reload"));
el("btn-reset-cd").addEventListener("click", () => void postInternal("/_internal/cooldown/reset", "Cooldown reset"));
el("usage-range").addEventListener("change", () => void loadUsage());
el("btn-config-load").addEventListener("click", () => void loadConfig());
el("btn-config-save").addEventListener("click", () => void saveConfig());
