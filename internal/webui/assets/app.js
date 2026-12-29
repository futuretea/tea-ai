"use strict";

// Keep auth token strictly in memory (never browser storage, cookies, or query strings).
let authToken = "", sessionMode = "", sessionCanMutate = false, sessionRole = "";
let currentETag = "", lastEventId = "";
let connGen = 0, connAbort = null, sseAbort = null, sseRetryTimer = null, sseBackoffMs = 1000, sseGen = 0;

const MAX_SSE_BUFFER_CHARS = 1024 * 1024;
const MAX_SSE_BACKOFF_MS = 30000;

const isLiveConn = (c) => c === connGen;
const isLiveSSE = (c, g) => c === connGen && g === sseGen;
const isManagementSession = () => sessionMode === "management";
const canCallManagementRead = () => Boolean(authToken) && isManagementSession() && !authToken.startsWith("tea_sk_");
const canCallManagementWrite = () => canCallManagementRead() && sessionCanMutate;
const eventsEndpoint = () => (sessionMode === "management" ? "/_internal/events" : sessionMode === "client" ? "/v1/tea-ai/events" : "");
const usageEndpoint = (r) => {
  const q = "?range=" + encodeURIComponent(r || "24h");
  return sessionMode === "management" ? "/_internal/usage" + q : sessionMode === "client" ? "/v1/tea-ai/usage" + q : "";
};

async function apiFetch(path, opts) {
  const headers = Object.assign({ Accept: "application/json" }, (opts && opts.headers) || {});
  if (authToken) headers.Authorization = "Bearer " + authToken;
  const init = Object.assign({}, opts, { headers });
  if (!init.signal && connAbort) init.signal = connAbort.signal;
  return fetch(path, init);
}

async function readErrorDetail(res) {
  try {
    const raw = (await res.text()).trim();
    if (!raw) return "";
    try {
      const p = JSON.parse(raw);
      if (p && typeof p.error === "string") return p.error;
      if (p && p.error && typeof p.error.message === "string") return p.error.message;
    } catch { return raw; }
    return raw;
  } catch { return ""; }
}

function format429Banner(res, detail) {
  const ra = res.headers && res.headers.get("Retry-After");
  return "Rate limited (HTTP 429)." + (ra ? " Retry after " + ra + "s." : "") + (detail ? " " + detail : "");
}

function disconnectWithBanner(msg, kind) {
  showBanner(msg, kind || "error");
  disconnect({ keepBanner: true });
}

async function handleAuthStatus(res, myConn) {
  if (res.status !== 401 && res.status !== 429) return false;
  const msg = res.status === 429
    ? format429Banner(res, await readErrorDetail(res))
    : "Session unauthorized (HTTP 401). Reconnect with valid credentials.";
  if (isLiveConn(myConn)) disconnectWithBanner(msg, "error");
  return true;
}

async function fetchJSON(path, myConn, label) {
  try {
    const res = await apiFetch(path);
    if (!isLiveConn(myConn) || (await handleAuthStatus(res, myConn))) return null;
    if (!res.ok) {
      showBanner("Failed to load " + label + " (HTTP " + String(res.status) + ").", "error");
      return null;
    }
    const data = await res.json();
    return isLiveConn(myConn) ? data : null;
  } catch {
    if (isLiveConn(myConn)) showBanner("Failed to load " + label + " (network error).", "error");
    return null;
  }
}

async function preflightJSON(path, myConn, errForStatus) {
  const res = await apiFetch(path);
  if (!isLiveConn(myConn)) return null;
  if (res.status === 429) { await handleAuthStatus(res, myConn); return null; }
  if (!res.ok) { disconnectWithBanner(errForStatus(res.status), "error"); return null; }
  const data = await res.json();
  return isLiveConn(myConn) ? data : null;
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
    if (evType === "snapshot") renderStatus(parsed, isManagementSession(), sessionCanMutate);
    else appendEventRow(evType, parsed);
  } catch { return; }
}

async function pumpSSEStream(reader, myConn, myGen) {
  const dec = new TextDecoder();
  let buf = "", discarding = false;
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done || !isLiveSSE(myConn, myGen)) break;
      const text = dec.decode(chunk.value, { stream: true });
      if (buf.endsWith("\r") && text.startsWith("\n")) buf = buf.slice(0, -1);
      buf += text.replace(/\r\n/g, "\n");
      let idx = buf.indexOf("\n\n");
      while (idx >= 0) {
        if (!isLiveSSE(myConn, myGen)) return;
        if (!discarding) parseSSEFrame(buf.slice(0, idx));
        discarding = false;
        buf = buf.slice(idx + 2);
        idx = buf.indexOf("\n\n");
      }
      if (buf.length > MAX_SSE_BUFFER_CHARS) { discarding = true; buf = buf.slice(-2); }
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
  if (res.status === 401 || res.status === 429) { await handleAuthStatus(res, myConn); return; }
  if (!res.ok || !res.body) {
    if (!isLiveSSE(myConn, myGen)) return;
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
  const path = eventsEndpoint();
  if (!authToken || !path) return;
  if (!isRetry) sseBackoffMs = 1000;
  const myConn = connGen, myGen = ++sseGen;
  sseAbort = new AbortController();
  const headers = { Accept: "text/event-stream" };
  if (lastEventId) headers["Last-Event-ID"] = lastEventId;
  el("sse-state").textContent = "connecting";
  try {
    const res = await apiFetch(path, { headers, signal: sseAbort.signal });
    if (isLiveSSE(myConn, myGen)) await handleEventsResponse(res, myConn, myGen);
  } catch { scheduleSSEReconnect(myConn, myGen); }
}

function stopEvents() {
  sseGen += 1;
  if (sseRetryTimer) { clearTimeout(sseRetryTimer); sseRetryTimer = null; }
  if (sseAbort) sseAbort.abort();
  sseAbort = null;
  el("sse-state").textContent = "idle";
}

async function loadUsage() {
  if (!authToken || !sessionMode) return;
  const myConn = connGen;
  const path = usageEndpoint(el("usage-range").value || "24h");
  const data = path ? await fetchJSON(path, myConn, "usage summary") : null;
  if (data && isLiveConn(myConn)) renderUsageTable(data);
}

async function loadStatus(path, canManage, myConn) {
  const st = await fetchJSON(path, myConn, "status");
  if (st && isLiveConn(myConn)) renderStatus(st, canManage, canManage && sessionCanMutate);
}

async function loadConfig() {
  if (!canCallManagementRead()) { el("config-etag").textContent = "etag: management mode required"; return; }
  const myConn = connGen;
  try {
    const res = await apiFetch("/_internal/config", { headers: { Accept: "application/yaml" } });
    if (!isLiveConn(myConn) || (await handleAuthStatus(res, myConn))) return;
    if (!res.ok) {
      el("config-etag").textContent = "etag: unavailable (" + String(res.status) + ")";
      showBanner("Failed to load config.yaml (HTTP " + String(res.status) + ").", "error");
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
  const err = !canCallManagementRead()
    ? "Management token is required to save config.yaml."
    : !sessionCanMutate
      ? "Mutations are disabled in safe_mode."
      : !currentETag ? "Load config.yaml first to acquire an ETag." : "";
  if (err) showBanner(err, "error");
  return !err;
}

async function applySaveConfigResponse(res, myConn) {
  if (await handleAuthStatus(res, myConn)) return;
  if (res.status === 412) { showBanner("Conflict (412): config.yaml changed concurrently. Click Refresh and retry.", "error"); return; }
  if (!res.ok) {
    const errText = await readErrorDetail(res);
    if (isLiveConn(myConn)) showBanner("Save failed (" + String(res.status) + "): " + errText, "error");
    return;
  }
  currentETag = res.headers.get("ETag") || currentETag;
  el("config-etag").textContent = "etag: " + currentETag;
  showBanner("config.yaml saved and reloaded.", "ok");
  await refreshAll({ keepBanner: true, afterConfigSave: true });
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

async function loadUserInitialUsage(myConn) {
  const selectedRange = el("usage-range").value || "24h";
  const data24h = await fetchJSON(usageEndpoint("24h"), myConn, "usage summary");
  if (!data24h || !isLiveConn(myConn)) return;
  renderUserUsageSummary(data24h.summary);
  if (selectedRange === "24h") renderUsageTable(data24h);
  else await loadUsage();
}

async function connectClientKey(myConn) {
  sessionCanMutate = false;
  setPanelVisibility(false, false);
  setManagementControlsEnabled(false, true);
  el("config-etag").textContent = "etag: management mode required";
  const me = await preflightJSON("/v1/tea-ai/me", myConn, (s) => "Client key authentication failed (HTTP " + String(s) + ").");
  if (!me) return;
  sessionRole = String(me.role || "user");
  if (sessionRole === "admin" || sessionRole === "readonly") {
    setPanelVisibility(true, false);
    await Promise.all([loadStatus("/v1/tea-ai/status", false, myConn), loadUsage()]);
    if (isLiveConn(myConn)) void startEvents(false);
    return;
  }
  renderUserSummary(me);
  await loadUserInitialUsage(myConn);
}

async function connectManagement(myConn, opts) {
  const keepBanner = Boolean(opts && opts.keepBanner);
  const afterConfigSave = Boolean(opts && opts.afterConfigSave);
  stopEvents();
  const errMsg = (s) => (s === 401 && afterConfigSave
    ? "config.yaml saved; management secret rotated — reconnect with the new secret."
    : "Authentication failed (HTTP " + String(s) + ").");
  const health = await preflightJSON("/_internal/health", myConn, errMsg);
  if (!health) return;
  sessionCanMutate = Boolean(health.can_mutate);
  renderHealthHeader(health, sessionCanMutate);
  if (!keepBanner && !sessionCanMutate) showBanner("Connected in safe_mode (read-only view; mutations disabled).", "ok");
  await Promise.all([loadStatus("/_internal/status", true, myConn), loadUsage(), loadConfig()]);
  if (isLiveConn(myConn)) void startEvents(false);
}

async function refreshAll(opts) {
  if (!(opts && opts.keepBanner)) clearBanner();
  const myConn = connGen;
  try {
    if (sessionMode === "client") await connectClientKey(myConn);
    else if (sessionMode === "management") await connectManagement(myConn, opts);
  } catch {
    if (isLiveConn(myConn)) disconnectWithBanner("Connection failed (network error).", "error");
  }
}

async function postInternal(path, label) {
  if (!canCallManagementWrite()) return;
  const myConn = connGen;
  try {
    const res = await apiFetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
    if (!isLiveConn(myConn) || (await handleAuthStatus(res, myConn))) return;
    if (!res.ok) {
      const detail = await readErrorDetail(res);
      if (isLiveConn(myConn)) showBanner(label + " failed (HTTP " + String(res.status) + ")" + (detail ? ": " + detail : "."), "error");
      return;
    }
    showBanner(label + " succeeded.", "ok");
    await refreshAll({ keepBanner: true });
  } catch {
    if (isLiveConn(myConn)) showBanner(label + " failed (network error).", "error");
  }
}

function disconnect(opts) {
  const keepBanner = Boolean(opts && opts.keepBanner);
  connGen += 1;
  if (connAbort) connAbort.abort();
  connAbort = null;
  stopEvents();
  authToken = ""; sessionMode = ""; sessionCanMutate = false; sessionRole = "";
  currentETag = ""; lastEventId = ""; sseBackoffMs = 1000;
  resetDashboardView();
  setPanelVisibility(true, true);
  setManagementControlsEnabled(true, false);
  if (!keepBanner) clearBanner();
}

function handleAuthSubmit(e) {
  e.preventDefault();
  const modeEl = el("auth-mode");
  const nextMode = modeEl && modeEl.value === "client" ? "client" : "management";
  const nextToken = el("token-input").value.trim();
  if (!nextToken) {
    disconnectWithBanner("Enter a bearer token: local daemon.json token or management secret (Local / Management), or a tea_sk_* client key (Client Key).", "error");
    return;
  }
  if (nextMode === "management" && nextToken.startsWith("tea_sk_")) {
    disconnectWithBanner("Detected a tea_sk_* client key. Switch mode to Client Key to avoid management IP ban.", "error");
    return;
  }
  disconnect();
  authToken = nextToken;
  sessionMode = nextMode;
  connAbort = new AbortController();
  void refreshAll();
}

el("auth-form").addEventListener("submit", handleAuthSubmit);
el("btn-disconnect").addEventListener("click", () => disconnect());
el("btn-reload").addEventListener("click", () => void postInternal("/_internal/reload", "Config reload"));
el("btn-reset-cd").addEventListener("click", () => void postInternal("/_internal/cooldown/reset", "Cooldown reset"));
el("usage-range").addEventListener("change", () => void loadUsage());
el("btn-config-load").addEventListener("click", () => void loadConfig());
el("btn-config-save").addEventListener("click", () => void saveConfig());
const authModeEl = el("auth-mode");
if (authModeEl) {
  authModeEl.addEventListener("change", syncTokenPlaceholder);
  syncTokenPlaceholder();
}
