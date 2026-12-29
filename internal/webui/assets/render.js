"use strict";

// Pure DOM rendering helpers for the embedded tea-ai Web UI (textContent/createElement only).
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

function cooldownRemainingSeconds(item) {
  if (item && item.until) {
    const ms = Date.parse(item.until);
    if (Number.isFinite(ms)) return Math.max(0, Math.ceil((ms - Date.now()) / 1000));
  }
  const fallback = Number(item && item.remaining_seconds);
  return Number.isFinite(fallback) ? Math.max(0, Math.ceil(fallback)) : 0;
}

function setManagementControlsEnabled(enabled, safeMode) {
  const canMutate = Boolean(enabled) && !safeMode;
  el("btn-reload").disabled = !canMutate;
  el("btn-reset-cd").disabled = !canMutate;
  el("btn-config-load").disabled = !enabled;
  el("btn-config-save").disabled = !canMutate;
}

function renderUsageSummary(u) {
  const totalTok = (u.input_tokens || 0) + (u.output_tokens || 0) + (u.cache_read_tokens || 0) + (u.cache_write_tokens || 0);
  el("stat-req").textContent = String(u.requests || 0);
  el("stat-tok").textContent = fmtTokens(totalTok);
  el("stat-usd").textContent = fmtUSD(u.cost_usd);
}

function renderStatus(st, token) {
  const safe = Boolean(st.safe_mode);
  const isClientKey = typeof token === "string" && token.startsWith("tea_sk_");
  el("badge-version").textContent = "v" + (st.version || "?");
  el("badge-mode").textContent = st.mode || "local";
  el("badge-safe").classList.toggle("hidden", !safe);
  setManagementControlsEnabled(!isClientKey, safe);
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
    row.textContent = key + " — " + (item.reason || "cooling") + " (" + String(cooldownRemainingSeconds(item)) + "s)";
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
