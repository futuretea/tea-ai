"use strict";

// Keep auth token strictly in memory (never browser storage, cookies, or query strings).
let authToken = "";
let currentETag = "";
let sseAbort = null;
let sseGen = 0;
let lastEventId = "";

const el = (id) => document.getElementById(id);

function showBanner(msg, kind) {
  const b = el("banner");
  b.textContent = msg;
  b.className = "banner" + (kind ? " " + kind : "");
}

function clearBanner() {
  el("banner").className = "banner hidden";
}

function fmtTokens(n) {
  const v = Number(n || 0);
  if (v >= 1e6) return (v / 1e6).toFixed(2) + "M";
  if (v >= 1e3) return (v / 1e3).toFixed(1) + "k";
  return String(v);
}

function fmtUSD(v) {
  return "$" + Number(v || 0).toFixed(4);
}

async function apiFetch(path, opts) {
  const headers = Object.assign({ Accept: "application/json" }, (opts && opts.headers) || {});
  if (authToken) headers.Authorization = "Bearer " + authToken;
  return fetch(path, Object.assign({}, opts, { headers }));
}

function setManagementControlsEnabled(enabled) {
  el("btn-reload").disabled = !enabled;
  el("btn-reset-cd").disabled = !enabled;
  el("btn-config-load").disabled = !enabled;
  el("btn-config-save").disabled = !enabled;
}

function renderUsageSummary(u) {
  el("stat-req").textContent = String(u.requests || 0);
  el("stat-tok").textContent = fmtTokens((u.input_tokens || 0) + (u.output_tokens || 0));
  el("stat-usd").textContent = fmtUSD(u.cost_usd);
}

function renderStatus(st) {
  el("badge-version").textContent = "v" + (st.version || "?");
  el("badge-mode").textContent = st.mode || "local";
  el("badge-safe").classList.toggle("hidden", !st.safe_mode);
  el("btn-config-save").disabled = Boolean(st.safe_mode) || authToken.startsWith("tea_sk_");
  el("stat-pg").textContent = String(st.providers_count || 0) + " / " + String(st.groups_count || 0);
  renderUsageSummary(st.usage_24h || {});
  const cd = Array.isArray(st.cooldowns) ? st.cooldowns : [];
  const inf = Array.isArray(st.in_flight) ? st.in_flight : [];
  el("stat-live").textContent = String(inf.length) + " / " + String(cd.length);
  renderCooldowns(cd);
}

function renderUserSummary(me) {
  const day = (me.used && me.used.day) || {};
  el("badge-version").textContent = me.name || me.key_id || "client";
  el("badge-mode").textContent = "role=" + (me.role || "user");
  el("badge-safe").classList.add("hidden");
  el("stat-pg").textContent = "scoped key";
  el("stat-req").textContent = "-";
  el("stat-tok").textContent = fmtTokens(day.tokens);
  el("stat-usd").textContent = fmtUSD(day.usd);
  el("stat-live").textContent = String(me.in_flight || 0) + " / -";
  el("cooldown-list").textContent = "Global cooldowns require admin or readonly role.";
}

function renderCooldowns(items) {
  const box = el("cooldown-list");
  box.textContent = "";
  if (items.length === 0) {
    box.textContent = "No active cooldowns.";
    return;
  }
  for (const item of items) {
    const row = document.createElement("div");
    row.className = "mono";
    const key = [item.provider, item.key_id, item.model].filter(Boolean).join("/");
    row.textContent = key + " — " + (item.reason || "cooling") + " (" + String(item.remaining_seconds || 0) + "s)";
    box.appendChild(row);
  }
}

function appendUsageRow(tbody, cells) {
  const tr = document.createElement("tr");
  for (const text of cells) {
    const td = document.createElement("td");
    td.textContent = text;
    tr.appendChild(td);
  }
  tbody.appendChild(tr);
}

function renderUsageTable(report) {
  const tbody = el("usage-rows");
  tbody.textContent = "";
  const list = Array.isArray(report.by_model) ? report.by_model : [];
  if (list.length === 0) {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = 4;
    td.className = "muted";
    td.textContent = "No recorded usage in this range.";
    tr.appendChild(td);
    tbody.appendChild(tr);
    return;
  }
  for (const row of list) {
    appendUsageRow(tbody, [
      String(row.provider || "") + "/" + String(row.model || ""),
      String(row.requests || 0),
      fmtTokens(row.total_tokens),
      fmtUSD(row.cost_usd),
    ]);
  }
}

function appendEventRow(evType, data) {
  const list = el("event-list");
  const li = document.createElement("li");
  const ts = data.ts ? new Date(data.ts * 1000).toLocaleTimeString() : new Date().toLocaleTimeString();
  const detail = [data.provider, data.model, data.status_code, data.reason].filter(Boolean).join(" ");
  li.textContent = "[" + ts + "] " + evType + (detail ? " · " + detail : "");
  list.prepend(li);
  while (list.children.length > 50) list.removeChild(list.lastChild);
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
    if (evType === "snapshot") renderStatus(parsed);
    else appendEventRow(evType, parsed);
  } catch {
    return;
  }
}

async function pumpSSEStream(reader) {
  const dec = new TextDecoder();
  let buf = "";
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done) break;
      buf += dec.decode(chunk.value, { stream: true });
      let idx = buf.indexOf("\n\n");
      while (idx >= 0) {
        parseSSEFrame(buf.slice(0, idx));
        buf = buf.slice(idx + 2);
        idx = buf.indexOf("\n\n");
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

async function startEvents() {
  stopEvents();
  if (!authToken) return;
  const myGen = ++sseGen;
  sseAbort = new AbortController();
  const headers = { Accept: "text/event-stream" };
  if (lastEventId) headers["Last-Event-ID"] = lastEventId;
  el("sse-state").textContent = "connecting";
  try {
    const res = await apiFetch("/v1/tea-ai/events", { headers, signal: sseAbort.signal });
    if (myGen !== sseGen) return;
    if (!res.ok || !res.body) {
      el("sse-state").textContent = "HTTP " + String(res.status);
      return;
    }
    el("sse-state").textContent = "live";
    await pumpSSEStream(res.body.getReader());
    if (myGen === sseGen) el("sse-state").textContent = "closed";
  } catch {
    if (myGen === sseGen) el("sse-state").textContent = "stopped";
  }
}

function stopEvents() {
  sseGen += 1;
  if (sseAbort) sseAbort.abort();
  sseAbort = null;
  el("sse-state").textContent = "idle";
}

async function loadUsage() {
  if (!authToken) return;
  const range = el("usage-range").value || "24h";
  const res = await apiFetch("/v1/tea-ai/usage?range=" + encodeURIComponent(range));
  if (res.ok) renderUsageTable(await res.json());
}

async function loadConfig() {
  if (!authToken || authToken.startsWith("tea_sk_")) {
    el("config-etag").textContent = "etag: management token required";
    return;
  }
  const res = await apiFetch("/_internal/config", { headers: { Accept: "application/yaml" } });
  if (!res.ok) {
    el("config-etag").textContent = "etag: unavailable (" + String(res.status) + ")";
    return;
  }
  currentETag = res.headers.get("ETag") || "";
  el("config-etag").textContent = "etag: " + (currentETag || "-");
  el("config-editor").value = await res.text();
}

async function saveConfig() {
  if (!authToken || !currentETag) {
    showBanner("Load config.yaml first to acquire an ETag.", "error");
    return;
  }
  const res = await apiFetch("/_internal/config", {
    method: "PUT",
    headers: { "Content-Type": "application/yaml", "If-Match": currentETag },
    body: el("config-editor").value,
  });
  if (res.status === 412) {
    showBanner("Conflict (412): config.yaml changed concurrently. Click Refresh and retry.", "error");
    return;
  }
  if (!res.ok) {
    showBanner("Save failed (" + String(res.status) + "): " + (await res.text()), "error");
    return;
  }
  currentETag = res.headers.get("ETag") || currentETag;
  el("config-etag").textContent = "etag: " + currentETag;
  showBanner("config.yaml saved and reloaded.", "ok");
}

async function connectClientKey() {
  // Never call /_internal/* with a tea_sk_* client key to avoid management IP ban.
  setManagementControlsEnabled(false);
  el("config-etag").textContent = "etag: management token required";
  const meRes = await apiFetch("/v1/tea-ai/me");
  if (!meRes.ok) {
    showBanner("Client key authentication failed (HTTP " + String(meRes.status) + ").", "error");
    return;
  }
  const me = await meRes.json();
  if (me.role === "admin" || me.role === "readonly") {
    const stRes = await apiFetch("/v1/tea-ai/status");
    if (stRes.ok) renderStatus(await stRes.json());
    await loadUsage();
    void startEvents();
    return;
  }
  renderUserSummary(me);
  await loadUsage();
}

async function connectManagementSecret() {
  const hRes = await apiFetch("/_internal/health");
  if (!hRes.ok) {
    showBanner("Authentication failed (HTTP " + String(hRes.status) + ").", "error");
    return;
  }
  const health = await hRes.json();
  el("badge-version").textContent = "v" + (health.version || "?");
  el("badge-mode").textContent = "management";
  setManagementControlsEnabled(true);
  await loadConfig();
  showBanner("Connected with management secret (config and daemon controls enabled).", "ok");
}

async function refreshAll() {
  clearBanner();
  if (authToken.startsWith("tea_sk_")) {
    await connectClientKey();
    return;
  }
  const stRes = await apiFetch("/v1/tea-ai/status");
  if (stRes.ok) {
    setManagementControlsEnabled(true);
    renderStatus(await stRes.json());
    await Promise.all([loadUsage(), loadConfig()]);
    void startEvents();
    return;
  }
  if (stRes.status === 401) {
    await connectManagementSecret();
    return;
  }
  showBanner("Authentication failed (HTTP " + String(stRes.status) + ").", "error");
}

async function postInternal(path, label) {
  if (!authToken || authToken.startsWith("tea_sk_")) return;
  const res = await apiFetch(path, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
  if (!res.ok) {
    showBanner(label + " failed (HTTP " + String(res.status) + ").", "error");
    return;
  }
  showBanner(label + " succeeded.", "ok");
  await refreshAll();
}

function disconnect() {
  stopEvents();
  authToken = "";
  currentETag = "";
  lastEventId = "";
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
  setManagementControlsEnabled(true);
  clearBanner();
}

el("auth-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const nextToken = el("token-input").value.trim();
  disconnect();
  authToken = nextToken;
  if (authToken) void refreshAll();
});
el("btn-disconnect").addEventListener("click", disconnect);
el("btn-reload").addEventListener("click", () => void postInternal("/_internal/reload", "Config reload"));
el("btn-reset-cd").addEventListener("click", () => void postInternal("/_internal/cooldown/reset", "Cooldown reset"));
el("usage-range").addEventListener("change", () => void loadUsage());
el("btn-config-load").addEventListener("click", () => void loadConfig());
el("btn-config-save").addEventListener("click", () => void saveConfig());
