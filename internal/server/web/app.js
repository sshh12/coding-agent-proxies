"use strict";
// Dashboard for the local proxy. Plain DOM + inline SVG; all data via /api/*.
// Every API-derived string is inserted with textContent (never innerHTML).

const ADMIN = document.querySelector('meta[name="cap-admin"]').content;
const SLOTS = 8; // categorical slots (fixed order); a 9th+ series folds into "Other"
const MAX_SERIES = 7; // keep one slot's worth of room for "Other"

const store = {
  get(k, d) { try { const v = localStorage.getItem("cap:" + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem("cap:" + k, JSON.stringify(v)); } catch { /* private mode */ } },
};

const state = {
  tab: "accounts", // the hash picks another one; without a hash the page opens on Accounts
  period: store.get("period", "day"),
  by: store.get("by", "account"),
  n: store.get("n", {}),
  range: store.get("range", ""),
  measure: "value", // each page opens with subscriptions included
  managed: store.get("managed", false), // off by default: plan usage has no saved key
  key: store.get("key", ""), // secret fingerprint; "" = all keys
};
if (![...document.querySelectorAll("#by option")].some((o) => o.value === state.by)) state.by = "account"; // a grouping that no longer exists
let keyOptions = [];
const RANGES = { day: [14, 30, 60, 90, 180], week: [8, 12, 26, 52, 104], month: [6, 12, 24, 36, 60], quarter: [4, 8, 12, 20], year: [2, 3, 5, 10] };
const DEFAULT_N = { day: 30, week: 12, month: 12, quarter: 8, year: 3 };
const DATE_RANGES = { ytd: "Year to date (YTD)", year: "Past year", "last-year": "Previous calendar year" };
const rangeText = (d) => DATE_RANGES[d.range] || `Last ${d.buckets.length} ${d.period}s`;

// ---------- utilities -----------------------------------------------------------

function el(tag, attrs = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") n.className = v;
    else if (k === "text") n.textContent = v;
    else if (k.startsWith("on")) n.addEventListener(k.slice(2), v);
    else if (k === "style") n.setAttribute("style", v);
    else n.setAttribute(k, v === true ? "" : v);
  }
  for (const c of kids.flat()) if (c !== null && c !== undefined && c !== false) n.append(c instanceof Node ? c : document.createTextNode(String(c)));
  return n;
}
const SVGNS = "http://www.w3.org/2000/svg";
function sv(tag, attrs = {}) {
  const n = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs)) if (v !== undefined) n.setAttribute(k, v);
  return n;
}

async function api(path, opts = {}) {
  const res = await fetch(path, {
    ...opts,
    headers: { "X-Cap-Admin": ADMIN, ...(opts.body ? { "Content-Type": "application/json" } : {}), ...(opts.headers || {}) },
  });
  let body = null;
  try { body = await res.json(); } catch { /* empty */ }
  if (!res.ok) throw new Error((body && body.error) || res.statusText);
  return body;
}

function usd(v) {
  if (!v) return "$0.00";
  const a = Math.abs(v);
  if (a < 0.01) return "$" + v.toFixed(4);
  if (a < 1000) return "$" + v.toFixed(2);
  return "$" + v.toLocaleString(undefined, { maximumFractionDigits: 0 });
}
function compact(n) {
  if (n === undefined || n === null) return "–";
  const a = Math.abs(n);
  if (a < 1000) return String(n);
  if (a < 1e6) return (n / 1e3).toFixed(a < 1e4 ? 1 : 0) + "K";
  if (a < 1e9) return (n / 1e6).toFixed(a < 1e7 ? 2 : 1) + "M";
  return (n / 1e9).toFixed(2) + "B";
}
// What the same usage would cost at API list price. Plan usage costs $0 but has a value.
const valueOf = (t) => Math.max(t.cost_usd || 0, t.value_usd || 0);
const planValue = (t) => { const v = valueOf(t) - (t.cost_usd || 0); return v >= 0.01 ? v : 0; };
const planText = (v) => `${usd(v)} used on your subscriptions (value at API prices)`;
const measured = (t) => (state.measure === "value" ? valueOf(t) : t.cost_usd || 0);
const sumOf = (totals) => totals.reduce((s, t) => ({ cost_usd: s.cost_usd + (t.cost_usd || 0), value_usd: s.value_usd + valueOf(t) }), { cost_usd: 0, value_usd: 0 });
const tokensOf = (t) => (t.input_tokens || 0) + (t.cache_read_tokens || 0) + (t.cache_write_tokens || 0) + (t.output_tokens || 0);
function when(ts) {
  const d = new Date(ts);
  return d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

// Color follows the entity, never its rank: slots persist per dimension.
function colorFor(dim, name) {
  if (name === "Other") return "var(--other)";
  if (dim === "account") return unitColor(name);
  if (dim === "key") return keyColor(name);
  if (dim === "billing") return billingColor(name);
  const map = store.get("colors:" + dim, {});
  if (map[name] === undefined) {
    const used = new Set(Object.values(map));
    let slot = [...Array(SLOTS).keys()].find((i) => !used.has(i));
    if (slot === undefined) { // evict the oldest assignment
      const oldest = Object.keys(map)[0];
      slot = map[oldest];
      delete map[oldest];
    }
    map[name] = slot;
    store.set("colors:" + dim, map);
  }
  return `var(--s${map[name] + 1})`;
}

const tip = document.getElementById("tooltip");
function showTip(evt, build) {
  tip.replaceChildren(...build());
  tip.hidden = false;
  const r = tip.getBoundingClientRect();
  const x = evt.clientX ?? (evt.target.getBoundingClientRect().left + 10);
  const y = evt.clientY ?? (evt.target.getBoundingClientRect().top + 10);
  let left = x + 14, top = y + 14;
  if (left + r.width > innerWidth - 8) left = x - r.width - 14;
  if (top + r.height > innerHeight - 8) top = y - r.height - 14;
  tip.style.left = Math.max(8, left) + "px";
  tip.style.top = Math.max(8, top) + "px";
}
function hideTip() { tip.hidden = true; }

// banner shows one line per notice: a string, or [icon, text].
function banner(...notices) {
  const b = document.getElementById("banner");
  const lines = notices.filter(Boolean).map((n) => (Array.isArray(n) ? n : ["warn", n]));
  b.hidden = !lines.length;
  b.replaceChildren(...lines.map(([kind, text]) => el("p", { class: "note" }, icon(kind), el("span", {}, ...withCode(text)))));
}
// Server messages mark commands with backticks.
const withCode = (text) => String(text).split("`").map((part, i) => (i % 2 ? el("code", { text: part }) : part));
const unreachable = (e) => `can't reach the local proxy (${e.message})`;
// A key that isn't saved here has one name on this page: "Other API key", plus its last characters.
const keyName = (name) => name.replace(/^external (?=…|#)/, "Other API key ").replace(/^external( \(no key\))?$/, "Other API key");

// ---------- tabs & theme ----------------------------------------------------------

function setTab(name) {
  state.tab = name;
  if (location.hash !== "#" + name) history.replaceState(null, "", "#" + name);
  for (const b of document.querySelectorAll("#tabs button")) b.setAttribute("aria-selected", String(b.dataset.tab === name));
  for (const s of document.querySelectorAll(".tab")) s.hidden = s.id !== "tab-" + name;
  if (name !== "usage") banner(""); // its warnings belong to the usage numbers
  ({ accounts: loadAccounts, usage: loadUsage, requests: () => loadRequests(true), subscriptions: loadSubscriptions, keys: loadKeys, pricing: loadPricing })[name]();
}
document.getElementById("tabs").addEventListener("click", (e) => { if (e.target.dataset.tab) setTab(e.target.dataset.tab); });

const themeSel = document.getElementById("theme");
themeSel.value = store.get("theme", "");
function applyTheme() {
  if (themeSel.value) document.documentElement.dataset.theme = themeSel.value;
  else delete document.documentElement.dataset.theme;
}
themeSel.addEventListener("change", () => { store.set("theme", themeSel.value); applyTheme(); if (state.tab === "usage") renderChart(); });
applyTheme();
document.getElementById("ver").textContent = document.querySelector('meta[name="cap-version"]').content;

const widgetToggle = document.getElementById("widget-toggle");
if (widgetToggle) {
  const error = document.getElementById("widget-error");
  let pending = false, seq = 0;
  async function syncWidget(enabled) {
    if (pending) return;
    const post = enabled !== undefined, request = ++seq;
    if (post) pending = widgetToggle.disabled = true;
    try {
      const result = await api("/api/widget", { signal: AbortSignal.timeout(15000),
        ...(post ? { method: "POST", body: JSON.stringify({ enabled }) } : {}) });
      if (request !== seq) return;
      widgetToggle.setAttribute("aria-checked", String(result.enabled));
      widgetToggle.disabled = false;
      error.hidden = true;
    } catch (e) {
      if (request !== seq) return;
      error.textContent = post ? e.message : "Can't check the Windows widget. Retrying…";
      error.hidden = false;
      widgetToggle.disabled = !post;
    } finally { if (post) pending = false; }
  }
  widgetToggle.addEventListener("click", () => syncWidget(widgetToggle.getAttribute("aria-checked") !== "true"));
  const checkWidget = () => { if (!document.hidden) syncWidget(); };
  document.addEventListener("visibilitychange", checkWidget);
  setInterval(checkWidget, 15000);
  checkWidget();
}

// ---------- accounts tab --------------------------------------------------------------
// Draws GET /api/status. The server decides every number, label and severity; this only
// lays them out. The page refreshes every few seconds, so updates are patched into the
// existing nodes (morph): focus, hover and text selection survive.

let statusDoc = null;
let statusSeq = 0, statusShown = 0; // drop an answer that is older than the one on screen
let statusPosts = 0, statusPolling = false;
let clockSkew = 0; // server clock minus browser clock

const ICONS = {
  warn: ["M8 1.6 15 14.2H1Z", "M8 6.2v3.6M8 11.7v.6"],
  crit: ["M5.2 1.2h5.6l4 4v5.6l-4 4H5.2l-4-4V5.2Z", "M8 4.4v4.4M8 11v.6"],
  info: ["M8 1.4a6.6 6.6 0 1 0 0 13.2A6.6 6.6 0 1 0 8 1.4Z", "M8 7.4v4M8 4.6v.6"],
  check: ["", "M3 8.6l3.2 3.2L13 4.8"],
  lock: ["", "M5 7V5a3 3 0 0 1 6 0v2M3 7h10v7H3Z"],
};
function icon(kind, label) {
  const [shape, mark] = ICONS[kind];
  const n = sv("svg", { class: "icon " + kind, viewBox: "0 0 16 16", ...(label ? { role: "img", "aria-label": label } : { "aria-hidden": "true" }) });
  if (shape) n.append(sv("path", { class: "shape", d: shape }));
  n.append(sv("path", { class: "mark", d: mark }));
  return n;
}

const keyOf = (n) => (n.dataset ? n.dataset.k : undefined);

// morph turns `from` into `to` in place. Nodes are matched by data-k, else by position.
function morph(from, to) {
  if (from.nodeType === 1 && from.hasAttribute("data-keep")) return; // a form someone is filling in
  if (from.nodeType !== 1) {
    if (from.nodeValue !== to.nodeValue) from.nodeValue = to.nodeValue;
    return;
  }
  for (const a of [...from.attributes]) if (!to.hasAttribute(a.name)) from.removeAttribute(a.name);
  for (const a of to.attributes) if (from.getAttribute(a.name) !== a.value) from.setAttribute(a.name, a.value);
  const next = [...to.childNodes];
  const wanted = new Set(next.map(keyOf).filter((k) => k !== undefined));
  const keyed = new Map();
  for (const c of [...from.childNodes]) {
    const k = keyOf(c);
    if (k === undefined) continue;
    if (wanted.has(k)) keyed.set(k, c); else c.remove(); // remove first, so the rest need not move
  }
  let cur = from.firstChild;
  for (const n of next) {
    const k = keyOf(n);
    const match = k !== undefined ? keyed.get(k) : cur && keyOf(cur) === undefined ? cur : null;
    if (!match || match.nodeName !== n.nodeName) { from.insertBefore(n, cur); continue; }
    if (match === cur) cur = cur.nextSibling; else from.insertBefore(match, cur);
    keyed.delete(k);
    morph(match, n);
  }
  while (cur) { const n = cur.nextSibling; cur.remove(); cur = n; }
}
function patch(id, kids) {
  const host = document.getElementById(id);
  const next = host.cloneNode(false);
  next.append(...kids);
  morph(host, next);
}

function span(ms) {
  const m = Math.floor(ms / 60000);
  if (m < 1) return "under a minute";
  if (m < 60) return `${m}m`;
  if (m < 1440) return `${Math.floor(m / 60)}h ${m % 60}m`;
  return `${Math.floor(m / 1440)}d ${Math.floor((m % 1440) / 60)}h`;
}
function ago(ms) {
  if (ms < 10000) return "just now";
  return (ms < 60000 ? `${Math.floor(ms / 1000)}s` : span(ms)) + " ago";
}
const exact = (ts) => new Date(ts).toLocaleString(undefined, { weekday: "short", month: "short", day: "numeric", hour: "numeric", minute: "2-digit", timeZoneName: "short" });
const timeEl = (ts, text, cls) => el("time", { class: cls, datetime: ts, title: exact(ts), text });

const PAYING = { plan: ["Subscription", "included usage"], api: ["API budget", "API budget"], credits: ["Usage credits", "costs extra"] };

function routeLine(r, now) {
  let paying;
  if (PAYING[r.source]) {
    const [fallback, kind] = PAYING[r.source];
    const name = r.source_name || fallback;
    paying = ["Paid by ", el("strong", { text: name }), kind.toLowerCase() === name.toLowerCase() ? null : el("span", { class: "muted", text: ` · ${kind}` })];
  } else if (r.source === "none") {
    paying = [icon("crit"), el("strong", { text: "Refused" }), el("span", { class: "muted", text: " · nothing could pay for the last request" })];
  } else {
    paying = [el("span", { class: "muted", text: "No recent requests." })];
  }
  return el("div", { class: "route", "data-k": r.tool },
    el("code", { text: r.command || r.tool }),
    el("span", { class: "paying" }, ...paying),
    r.model ? el("span", { class: "model", text: r.model }) : null,
    el("span", { class: "muted last" }, r.last_used ? ["Last ran ", timeEl(r.last_used, ago(now - Date.parse(r.last_used)))] : "Never run"),
    r.note ? el("p", { class: "note", "data-k": "note" }, icon("info"), el("span", {}, ...withCode(r.note))) : null);
}

const STATUS = { // icon, and what to say when the server sent no note
  stale: ["info", "These numbers are old."],
  signin: ["warn", "Sign in again to see usage."],
  error: ["warn", "Couldn't read usage."],
  blocked: ["crit", "This budget is used up."],
};

function severityWord(r) {
  if (r.severity === "critical") return r.percent >= 100 ? "Used up" : "Almost used up";
  return r.severity === "warning" ? "Running low" : "";
}

function meterRow(r, now) {
  const known = r.percent !== null && r.percent !== undefined;
  const bar = r.type === "bar";
  let word = known ? severityWord(r) : "";
  if (word.toLowerCase() === String(r.value).toLowerCase()) word = "";
  const sev = { warning: "warn", critical: "crit" }[r.severity];
  const parts = (r.segments || []).map((s, i) => ({ ...s, color: i < SLOTS ? colorFor("segment", s.name) : "var(--other)" }));
  const segs = parts.filter((s) => s.share > 0);
  const width = (p) => `width:${Math.min(100, Math.max(0, p)).toFixed(2)}%`;
  let meter = null;
  if (bar && !known) meter = el("div", { class: "meter unknown", "aria-hidden": "true" });
  else if (bar) {
    meter = el("div", { class: "meter" + (segs.length ? " stack" : ""), role: "meter", "aria-label": r.label, "aria-valuemin": 0, "aria-valuemax": 100, "aria-valuenow": r.percent, "aria-valuetext": [r.value, word].filter(Boolean).join(", ") },
      ...(segs.length
        ? segs.map((s) => el("div", { "data-k": s.name, title: `${s.name} ${s.value}`, style: `${width(s.share)};background:${s.color}` }))
        : r.percent > 0 ? [el("div", { class: sev, style: width(r.percent) })] : []));
  }
  let reset = null;
  if (r.resets_at) {
    const left = Date.parse(r.resets_at) - now;
    reset = timeEl(r.resets_at, left > 0 ? `${r.ends || "Resets"} in ${span(left)}` : "Reset time has passed", "reset");
  }
  return el("div", { class: "usage-row", "data-k": r.id },
    el("div", { class: "usage-head" },
      el("span", { class: "usage-label", text: r.label }),
      reset,
      el("span", { class: known || !bar ? "usage-value" : "usage-value muted" },
        sev ? icon(sev, word ? undefined : "Needs attention") : null, word ? el("span", { class: "word", text: word }) : null, el("span", { class: known ? "pct" : "", text: r.value }))),
    meter,
    r.detail || parts.length ? el("div", { class: "legend" }, r.detail ? el("span", { "data-k": "detail", text: r.detail }) : null, ...parts.map((s) =>
      el("span", { "data-k": s.name }, el("i", { class: "swatch", style: `background:${s.color}` }), s.name, el("b", { text: s.value })))) : null);
}

// budgetRow: a budget card can be blocked just before 100% (a credit keeps a little in reserve),
// or for a reason that has nothing to do with the amount, which its note gives.
function budgetRow(a, r) {
  const credit = a.plan === "Monthly credit", out = { ...r, ends: r.ends || (credit ? "Expires" : "") };
  if (a.status !== "blocked" || r.percent == null) return out;
  return r.percent >= 98.9 ? { ...out, percent: 100 } : { ...out, severity: "normal", resets_at: credit ? null : r.resets_at };
}

function accountCard(a, now) {
  const old = ["stale", "signin", "error"].includes(a.status);
  const [mark, fallback] = STATUS[a.status] || ["info", ""];
  const note = a.note || fallback;
  const pick = a.kind === "budget" ? el("button", { class: "btn small", "data-k": "edit", "data-edit": "", "aria-label": `Edit ${a.name}`, title: "Opens the API Keys tab", text: "Edit" }) : null;
  const checked = a.checked_at
    ? [old ? "Numbers from " : "Checked ", timeEl(a.checked_at, ago(now - Date.parse(a.checked_at)))]
    : ["Not checked yet"];
  return el("article", { class: "card acct" + (old ? " old" : ""), "data-k": a.id, "aria-label": a.name },
    el("div", { class: "acct-head" },
      el("h3", { text: a.name }),
      a.plan ? el("span", { class: "badge", text: a.plan }) : null,
      pick),
    el("p", { class: "acct-sub muted" }, a.command ? el("code", { text: a.command }) : null, el("span", {}, ...checked)),
    note ? el("p", { class: "note", "data-k": "note" }, icon(mark), el("span", {}, ...withCode(note))) : null,
    ...(a.rows || []).map((r) => meterRow(a.kind === "budget" ? budgetRow(a, r) : r, now)),
    (a.rows || []).length || note ? null : el("p", { class: "muted", text: "No usage reported yet." }));
}

function eventRow(e, i, now) {
  const today = new Date(e.ts).toDateString() === new Date(now).toDateString();
  const time = new Date(e.ts).toLocaleString(undefined, { ...(today ? {} : { month: "short", day: "numeric" }), hour: "numeric", minute: "2-digit" });
  return el("li", { "data-k": `${e.ts}|${e.tool}|${e.from}|${e.to}` },
    timeEl(e.ts, time, "muted"),
    el("span", {}, el("strong", { text: e.from || "?" }), " → ", el("strong", { text: e.to || "?" })),
    el("span", { class: "reason", text: e.reason || "" }),
    el("span", { class: "muted model", text: e.model || e.tool || "" }));
}

function renderAccounts() {
  const now = Date.now() + clockSkew;
  const { routes, accounts, events } = statusDoc;
  updatePreviewAccounts();
  patch("routes", (routes || []).length ? routes.map((r) => routeLine(r, now)) : [el("p", { class: "muted" }, "No subscriptions are set up yet. Run ", el("code", { text: "apx accounts detect" }), " to add your Claude and Codex logins.")]);
  patch("account-list", (accounts || []).length ? accounts.map((a) => accountCard(a, now))
    : [el("div", { class: "card", "data-k": "empty" }, el("p", { class: "muted", text: "No subscriptions or budgets yet." }))]);
  patch("events", (events || []).length ? [el("ul", { class: "events" }, ...events.map((e, i) => eventRow(e, i, now)))] : [el("p", { class: "muted", text: "No switches yet." })]);
}

async function fetchStatus(path, body) {
  const seq = ++statusSeq;
  const doc = await api(path, { signal: AbortSignal.timeout(body ? 60000 : 15000), ...(body ? { method: "POST", body: JSON.stringify(body) } : {}) });
  if (!doc) throw new Error("The local proxy sent an empty answer");
  if (seq < statusShown) return;
  statusShown = seq;
  statusDoc = doc;
  clockSkew = doc.now ? Date.parse(doc.now) - Date.now() : 0;
}
async function postStatus(path, body) {
  statusPosts++;
  try { await fetchStatus(path, body); } finally { statusPosts--; }
}

function accountsMessage(text, isError) {
  const n = document.getElementById("acc-msg");
  if (n.textContent === text) return; // it is announced, so only touch it when it changes
  n.className = isError ? "err-text" : "muted";
  n.textContent = text;
}

async function loadAccounts() {
  if (statusPosts || statusPolling) return;
  statusPolling = true;
  loadRules();
  try {
    await fetchStatus("/api/status");
    accountsMessage("");
  } catch (e) {
    accountsMessage(statusDoc ? `Not updating: ${unreachable(e)}. These are the last numbers it sent.` : `Can't show your subscriptions and budgets: ${unreachable(e)}.`, true);
    if (!statusDoc) for (const id of ["routes", "events"]) patch(id, [el("p", { class: "muted", text: "Nothing to show yet." })]);
  } finally { statusPolling = false; }
  if (statusDoc) renderAccounts();
}

document.getElementById("acc-refresh").addEventListener("click", async (e) => {
  const b = e.currentTarget;
  if (b.getAttribute("aria-busy") === "true") return;
  b.setAttribute("aria-busy", "true"); // not disabled: that would drop keyboard focus
  b.textContent = "Refreshing…";
  try {
    await postStatus("/api/refresh", {});
    accountsMessage("");
    renderAccounts();
    await new Promise((r) => setTimeout(r, 1500)); // it answers at once and reads the plans after that
    await loadAccounts();
    document.getElementById("acc-live").textContent = "Asked for new numbers.";
  } catch (err) { accountsMessage(`Couldn't refresh: ${err.message}`, true); }
  b.removeAttribute("aria-busy");
  b.textContent = "Refresh";
});

document.getElementById("account-list").addEventListener("click", (e) => {
  if (e.target.closest("[data-edit]")) setTab("keys");
});

// ---------- routing rules ---------------------------------------------------------------
// Keep drafts separate from the polled document. CLI changes appear automatically
// unless the editor is open, in which case saving checks the original revision.
const ruleCode = document.getElementById("rules-code");
const ruleInput = document.getElementById("rules-input");
const editRules = document.getElementById("rules-edit");
const saveRules = document.getElementById("rules-save");
const cancelRules = document.getElementById("rules-cancel");
const ruleActions = document.getElementById("rules-actions");
const rulePreview = document.getElementById("rules-preview");
const ruleDecision = document.getElementById("rules-decision");
let savedRules = null, ruleVersion = 0, previewVersion = 0;

function updatePreviewAccounts() {
  const { tool, sub, fast } = rulePreview.elements;
  const codex = ["codex", "exec"].includes(tool.value);
  fast.disabled = fast.parentElement.hidden = codex;
  const options = (statusDoc?.accounts || []).filter(a => a.kind === "plan" && a.tool === (codex ? "codex" : "claude"));
  const key = JSON.stringify(options.map(a => [a.id, a.name]));
  if (key === sub.dataset.options) return;
  const current = sub.value;
  sub.dataset.options = key;
  sub.replaceChildren(new Option("Automatic login", ""), ...options.map(a => new Option(a.name + " (" + a.id + ")", a.id)));
  if (options.some(a => a.id === current)) sub.value = current;
  else if (current) {
    previewVersion++;
    ruleDecision.replaceChildren();
  }
}

function highlightPolicy(source) {
  const lines = source.split("\n").map((line) => {
    const row = el("span", { class: "rule-line" });
    const tokens = /"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|#.*|\w+|[^\w#'"]+|./g;
    for (const token of line.match(tokens) || []) {
      const kind = token.startsWith("#") ? "comment"
        : /^["']/.test(token) ? "string"
        : /^(start|live|offer_on_exit)$/.test(token) ? "phase"
        : /^(def|return|if|elif|else|for|in|or|and|not|lambda|True|False|None|pass|break|continue)$/.test(token) ? "keyword"
        : /^(ctx|budget_id|max|min|sorted|len|range|any|all)$/.test(token) ? "source"
        : /^\d+$/.test(token) ? "number" : "";
      row.append(kind ? el("span", { class: kind, text: token }) : token);
    }
    return row;
  });
  ruleCode.replaceChildren(...lines);
}

function renderRules(rules) {
  savedRules = rules;
  highlightPolicy(rules.trimEnd());
  editRules.disabled = false;
  for (const button of rulePreview.querySelectorAll("button")) button.disabled = false;
  ruleDecision.replaceChildren();
  previewVersion++;
}

async function loadRules() {
  if (!ruleInput.hidden) return;
  const version = ++ruleVersion;
  try {
    const doc = await api("/api/routing");
    if (version !== ruleVersion || !ruleInput.hidden || doc.rules === savedRules) return;
    renderRules(doc.rules);
    say("routing-msg", "");
  } catch (err) {
    if (version === ruleVersion) say("routing-msg", err.message, "err-text");
  }
}

function editingRules(editing) {
  ruleVersion++;
  previewVersion++;
  ruleDecision.replaceChildren();
  say("routing-msg", "");
  editRules.hidden = editing;
  ruleCode.parentElement.classList.toggle("editing", editing);
  ruleCode.tabIndex = editing ? -1 : 0;
  ruleCode.setAttribute("aria-hidden", String(editing));
  highlightPolicy(editing ? savedRules : savedRules.trimEnd());
  ruleCode.scrollTop = ruleCode.scrollLeft = 0;
  ruleActions.hidden = ruleInput.hidden = !editing;
  if (editing) {
    ruleInput.value = savedRules;
    ruleInput.scrollTop = ruleInput.scrollLeft = 0;
    ruleInput.rows = Math.max(12, Math.min(32, savedRules.trimEnd().split("\n").length + 1));
    ruleInput.focus({ preventScroll: true });
  } else editRules.focus({ preventScroll: true });
}

editRules.onclick = () => editingRules(true);
cancelRules.onclick = () => { editingRules(false); loadRules(); };
saveRules.onclick = async () => {
  ruleInput.readOnly = saveRules.disabled = cancelRules.disabled = true;
  try {
    const result = await api("/api/routing", {
      method: "POST", body: JSON.stringify({ rules: ruleInput.value, previous: savedRules }),
    });
    renderRules(result.rules);
    editingRules(false);
    say("routing-msg", "Policy saved.", "ok-text");
  } catch (err) {
    say("routing-msg", err.message, "err-text");
    ruleInput.focus();
  } finally {
    ruleInput.readOnly = saveRules.disabled = cancelRules.disabled = false;
  }
};
ruleInput.onscroll = () => {
  ruleCode.scrollTop = ruleInput.scrollTop;
  ruleCode.scrollLeft = ruleInput.scrollLeft;
};
ruleInput.onkeydown = (e) => {
  if (e.key === "Enter" && !e.ctrlKey && !e.metaKey && !e.isComposing) {
    const line = ruleInput.value.slice(0, ruleInput.selectionStart).split("\n").pop();
    const indent = line.match(/^\s*/)[0] + (line.trimEnd().endsWith(":") ? "    " : "");
    if (indent) {
      e.preventDefault();
      ruleInput.setRangeText("\n" + indent, ruleInput.selectionStart, ruleInput.selectionEnd, "end");
      ruleInput.dispatchEvent(new Event("input"));
    }
  }
  if ((e.ctrlKey || e.metaKey) && e.key === "s") { e.preventDefault(); saveRules.click(); }
};
rulePreview.oninput = ruleInput.oninput = (e) => {
  if (e.target === ruleInput) {
    highlightPolicy(ruleInput.value);
    ruleInput.onscroll();
  }
  updatePreviewAccounts();
  previewVersion++;
  ruleDecision.replaceChildren();
  say("routing-msg", "");
};
rulePreview.onsubmit = async (e) => {
  e.preventDefault();
  const version = ++previewVersion;
  const query = new URLSearchParams(new FormData(rulePreview));
  const tool = query.get("tool");
  if (["exec", "print", "sdk"].includes(tool)) {
    query.set("tool", tool === "exec" ? "codex" : "claude");
    query.set("mode", tool);
  }
  const explain = e.submitter?.value === "explain";
  ruleDecision.textContent = "Checking policy…";
  try {
    const d = await api("/api/routing/preview?" + query, {
      method: "POST", body: JSON.stringify({ explain, rules: ruleInput.hidden ? savedRules : ruleInput.value }),
    });
    if (version !== previewVersion) return;
    const line = (label, value) => el("div", {}, el("strong", { text: label }), " ", value);
    ruleDecision.replaceChildren(
      ...(d.project ? [line("Project", d.project)] : []),
      line("Start", !d.account ? "No subscription" : d.name + (d.account === d.subscription_last_here ? " · last used here" : "")),
      line("Live", (d.payments || []).join(" → ") || "No eligible source"),
      line("On exit", d.other ? (query.has("mode") ? "Rerun with --account " + d.other : "Offer " + d.other + " on interactive exit") : "None now"),
      ...[d.spent, ...(d.skipped || [])].filter(Boolean).map((text) => el("div", { class: "rule-note", text })));
    if (d.trace?.length) ruleDecision.append(el("pre", { class: "rule-trace", text: d.trace.join("\n") }));
  } catch (err) {
    if (version === previewVersion) ruleDecision.replaceChildren(el("span", { class: "err-text", text: err.message }));
  }
};

// ---------- account settings -----------------------------------------------------------
// Accounts of one program can have different settings. This says so, and copies one account's
// to the others. It works for any number of accounts.

const PROGRAM = { claude: "Claude", codex: "Codex" };
const subscriptions = document.getElementById("subscription-list");
let subscriptionSeq = 0;
async function loadSubscriptions() {
  if (!syncOpen) loadSync();
  const seq = ++subscriptionSeq;
  try {
    const accounts = await api("/api/subscriptions");
    if (seq !== subscriptionSeq) return;
    subscriptions.replaceChildren(...accounts.map((a) => subscriptionForm(a, accounts)));
    if (!accounts.length) subscriptions.append(el("p", { class: "muted", text: "No subscriptions found." }));
  } catch (e) { subscriptions.replaceChildren(el("p", { class: "err-text", text: e.message })); }
}

function aliasEditor(a, accounts, changed) {
  const id = "alias-" + a.id;
  const same = (x, y) => x.toLowerCase() === y.toLowerCase();
  const permanent = el("span", { class: "alias-chip permanent", title: "Permanent account ID" },
    icon("lock", "Permanent account ID"), a.id);
  const chips = el("div", { class: "alias-chips" });
  const error = el("span", { id: id + "-error", class: "err-text", role: "alert" });
  const input = el("input", { id, type: "text", placeholder: "New alias", spellcheck: "false", autocapitalize: "none",
    "aria-describedby": id + "-error", enterkeyhint: "done" });
  const add = el("button", { type: "button", class: "btn small", text: "+ Add", disabled: true });
  const field = el("div", { class: "alias-field" }, el("label", { for: id, text: "Aliases" }),
    el("div", { class: "alias-box" }, chips, el("div", { class: "alias-entry" }, input, add)), error);
  const names = a.aliases.filter((name) => !same(name, a.id));
  function clearError() {
    input.removeAttribute("aria-invalid");
    error.textContent = "";
    add.disabled = !input.value.trim();
  }
  function render() {
    chips.replaceChildren(permanent, ...names.map((name, i) => {
      const remove = el("button", { type: "button", "aria-label": "Remove " + name, title: "Remove " + name, text: "×" });
      remove.onclick = () => {
        names.splice(i, 1);
        render();
        input.focus();
        changed();
      };
      return el("span", { class: "alias-chip" }, el("span", { text: name }), remove);
    }));
    clearError();
  }
  function commit() {
    const name = input.value.trim();
    if (!name) return true;
    const owner = accounts.find((other) => other !== a &&
      (same(other.name, name) || other.aliases.some((x) => same(x, name))));
    if (!/^[a-z0-9][a-z0-9._-]{0,63}$/i.test(name)) {
      error.textContent = "Start with a letter or number. Use up to 64 letters, numbers, dots, hyphens or underscores.";
    } else if (same(a.id, name) || names.some((x) => same(x, name))) {
      error.textContent = "This account already has that alias.";
    } else if (owner) {
      error.textContent = `Already used by ${owner.name}.`;
    } else {
      names.push(name);
      input.value = "";
      render();
      changed();
      return true;
    }
    input.setAttribute("aria-invalid", "true");
    input.focus();
    input.select();
    return false;
  }
  add.onclick = () => { if (commit()) input.focus(); };
  input.oninput = clearError;
  input.onkeydown = (e) => {
    if (e.isComposing) return;
    if (e.key === "Enter") {
      e.preventDefault();
      commit();
    } else if (e.key === "Backspace" && !input.value && names.length) {
      e.preventDefault();
      chips.querySelectorAll("button")[names.length - 1].focus();
    } else if (e.key === "Escape" && input.value) {
      input.value = "";
      clearError();
      changed();
    }
  };
  render();
  return { field, commit, values: () => [...names, a.id], pending: () => !!input.value.trim() };
}

function subscriptionForm(a, accounts) {
  const name = el("input", { type: "text", name: "name", value: a.name, required: true, spellcheck: "false" });
  const aliases = aliasEditor(a, accounts, changed);
  const example = () => `apx ${a.tool} --account ${a.aliases[0]}`;
  const command = el("code", { text: example() });
  const msg = el("span", { role: "status" });
  const save = el("button", { type: "submit", class: "btn primary", text: "Save", disabled: true });
  const fields = el("fieldset", { class: "form", "aria-label": a.name },
    el("label", {}, "Display name", name), aliases.field, save);
  const form = el("form", { class: "subscription", "data-tool": a.tool, autocomplete: "off" },
    el("div", { class: "acct-head" }, el("h3", { text: PROGRAM[a.tool] }), a.plan ? el("span", { class: "badge", text: a.plan }) : null),
    fields,
    el("div", { class: "actions" }, command, msg));
  function say(text, error = false) {
    msg.className = error ? "err-text" : "ok-text";
    msg.textContent = text;
  }
  function changed() {
    say("");
    save.disabled = name.value.trim() === a.name && !aliases.pending() && aliases.values().join() === a.aliases.join();
  }
  form.oninput = changed;
  form.onsubmit = async (e) => {
    e.preventDefault();
    if (!aliases.commit()) return;
    const data = { name: name.value, aliases: aliases.values() };
    fields.disabled = true;
    try {
      const result = await api("/api/subscriptions/" + encodeURIComponent(a.id), { method: "POST", body: JSON.stringify(data) });
      Object.assign(a, result.find((x) => x.id === a.id));
      fields.setAttribute("aria-label", a.name);
      name.value = a.name;
      command.textContent = example();
      save.disabled = true;
      say("Saved.");
      if (!syncOpen) loadSync();
    } catch (err) { say(err.message, true); }
    finally { fields.disabled = false; }
  };
  return form;
}

let syncDoc = null; // GET /api/settings
let syncOpen = null; // {tool, from, to: null | [accounts with changes], picked: Set, busy, error}
let syncDone = {}; // tool -> lines about the last copy
let syncSeq = 0;

const listed = (names) => names.length < 2 ? names.join("") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
const count = (n, one) => `${n} ${one}${n === 1 ? "" : "s"}`;

async function loadSync() {
  try { syncDoc = await api("/api/settings"); } catch { return; } // the status above already says when nothing answers
  if (syncOpen && !syncDoc.tools.some((t) => t.tool === syncOpen.tool)) syncOpen = null;
  renderSync();
}

function syncLine(t) {
  const n = t.accounts.length, all = n === 2 ? "Both" : `All ${n}`, broken = t.accounts.filter((a) => a.error);
  if (broken.length) return ["warn", broken.map((a) => `${a.name}: ${a.error}.`).join(" ")];
  if (t.same) return ["check", `${all} ${PROGRAM[t.tool]} accounts have the same settings.`];
  return ["info", `Your ${n} ${PROGRAM[t.tool]} accounts don't have the same settings.`];
}

function syncTarget(a) {
  const changes = a.changes || [], busy = syncOpen.busy;
  const left = [];
  if ((a.servers || []).length) left.push(`Add ${count(a.servers.length, "MCP server")} there yourself with \`claude mcp add\`: ${listed(a.servers)}.`);
  if ((a.plugins || []).length) left.push(`Install ${count(a.plugins.length, "plugin")} there yourself with \`/plugin\`: ${listed(a.plugins)}.`);
  return el("div", { class: "sync-to", "data-k": a.id },
    el("label", { class: "check" }, el("input", { type: "checkbox", value: a.id, checked: syncOpen.picked.has(a.id), disabled: busy || !changes.length }),
      el("span", {}, a.name, changes.length || a.error ? null : el("span", { class: "muted", text: " · already the same" }))),
    a.error ? el("p", { class: "note err-text" }, icon("warn"), el("span", { text: `${a.error}.` })) : null,
    changes.length ? el("details", { open: syncOpen.to.filter((x) => (x.changes || []).length).length === 1 },
      el("summary", { text: count(changes.length, "change") }),
      el("table", {}, el("thead", {}, el("tr", {}, ...["Setting", "Now", "After"].map((h) => el("th", { scope: "col", text: h })))),
        el("tbody", {}, ...changes.map((c) => el("tr", {}, el("td", { text: c.name }), el("td", { class: "muted", text: c.now }), el("td", { text: c.new })))))) : null,
    ...left.map((text) => el("p", { class: "note" }, icon("info"), el("span", {}, ...withCode(text)))));
}

function syncForm(t) {
  const o = syncOpen, picked = o.to ? o.to.filter((a) => o.picked.has(a.id)) : [];
  return el("form", { class: "sync-form", "data-k": "form", "aria-label": `Sync ${PROGRAM[t.tool]} settings` },
    el("label", {}, "Use the settings of ", el("select", { name: "from", disabled: o.busy }, ...t.accounts.map((a) => el("option", { value: a.id, text: a.name, selected: a.id === o.from })))),
    o.to ? el("fieldset", {}, el("legend", { text: "Copy them to" }), ...o.to.map(syncTarget)) : o.error ? null : el("p", { class: "hint muted", text: "Comparing…" }),
    el("p", { class: "hint muted", text: "Logins, conversations and memory stay with each account. What gets replaced is saved in its settings-backup folder first." }),
    el("p", { class: "result err-text", role: "alert", text: o.error || "" }),
    el("div", { class: "actions" },
      el("button", { class: "btn primary", type: "submit", "aria-busy": o.busy ? "true" : null, disabled: !picked.length, text: o.busy ? "Copying…" : picked.length > 1 ? `Sync ${picked.length} accounts` : "Sync settings" }),
      el("button", { class: "btn", type: "button", "data-cancel": "", disabled: o.busy, text: "Cancel" })));
}

function renderSync() {
  const tools = (syncDoc && syncDoc.tools) || [], host = document.getElementById("sync-list");
  document.getElementById("sync-card").hidden = !tools.length;
  const active = document.activeElement, had = host.contains(active) ? active.name || active.value || active.className : null;
  const open = new Map([...host.querySelectorAll(".sync-to")].map((n) => [n.dataset.k, n.querySelector("details")?.open]));
  host.replaceChildren(...tools.map((t) => {
    const [mark, text] = syncLine(t), mine = syncOpen && syncOpen.tool === t.tool;
    return el("div", { class: "sync", "data-k": t.tool },
      el("div", { class: "sync-head" }, el("p", { class: "note" }, icon(mark), el("span", { text })),
        t.same || mine ? null : el("button", { class: "btn", type: "button", "data-sync": t.tool, "aria-label": `Sync ${PROGRAM[t.tool]} settings`, text: "Sync settings" })),
      mine ? syncForm(t) : null,
      el("div", { class: "result", role: "status" }, ...(syncDone[t.tool] || []).map(([cls, line]) => el("p", { class: cls, text: line }))));
  }));
  for (const n of host.querySelectorAll(".sync-to")) if (open.get(n.dataset.k) !== undefined && n.querySelector("details")) n.querySelector("details").open = open.get(n.dataset.k);
  if (had !== null) { // everything was drawn again: back to the same control, or the closest one left
    const same = [...host.querySelectorAll("select, input, button")].find((n) => !n.disabled && (n.name || n.value || n.className) === had);
    (same || host.querySelector("select:not(:disabled), button:not(:disabled)"))?.focus({ preventScroll: true });
  }
}

async function compareSync() {
  const o = syncOpen, seq = ++syncSeq;
  Object.assign(o, { to: null, error: "", picked: new Set() });
  renderSync();
  try {
    const d = await api(`/api/settings?from=${encodeURIComponent(o.from)}`);
    if (syncOpen !== o || seq !== syncSeq) return;
    o.to = d.to;
    o.picked = new Set(d.to.filter((a) => (a.changes || []).length).map((a) => a.id));
  } catch (e) {
    if (syncOpen !== o || seq !== syncSeq) return;
    o.error = `Couldn't compare: ${e.message}.`;
  }
  renderSync();
}

document.getElementById("sync-list").addEventListener("click", (e) => {
  const b = e.target.closest("button[data-sync]");
  if (b) {
    const t = syncDoc.tools.find((x) => x.tool === b.dataset.sync);
    syncOpen = { tool: t.tool, from: (t.accounts.find((a) => !a.error) || t.accounts[0]).id };
    syncDone = {};
    compareSync();
    document.querySelector("#sync-list select")?.focus({ preventScroll: true });
  } else if (e.target.closest("[data-cancel]")) {
    const tool = syncOpen.tool;
    syncOpen = null;
    renderSync();
    document.querySelector(`#sync-list [data-sync="${tool}"]`)?.focus({ preventScroll: true });
  }
});
document.getElementById("sync-list").addEventListener("change", (e) => {
  if (e.target.name === "from") { syncOpen.from = e.target.value; compareSync(); }
  else if (e.target.type === "checkbox") { syncOpen.picked[e.target.checked ? "add" : "delete"](e.target.value); renderSync(); }
});
document.getElementById("sync-list").addEventListener("submit", async (e) => {
  e.preventDefault();
  const o = syncOpen;
  if (!o || o.busy || !o.to) return;
  const from = syncDoc.tools.find((t) => t.tool === o.tool).accounts.find((a) => a.id === o.from).name;
  o.busy = true; o.error = "";
  renderSync();
  try {
    const d = await api("/api/settings", { method: "POST", body: JSON.stringify({ from: o.from, to: [...o.picked] }) });
    const good = d.accounts.filter((a) => !a.error);
    syncDone[o.tool] = [
      ...(good.length ? [["ok-text", `${listed(good.map((a) => a.name))} now ${good.length > 1 ? "have" : "has"} the settings of ${from}. Open sessions may need a restart to use them.`]] : []),
      ...good.filter((a) => a.saved).map((a) => ["muted", `The old settings of ${a.name} are in ${a.saved}`]),
      ...d.accounts.filter((a) => a.error).map((a) => ["err-text", `Not copied to ${a.name}: ${a.error}.`])];
    syncOpen = null;
    await loadSync();
  } catch (err) { o.error = `Not copied: ${err.message}.`; }
  o.busy = false;
  renderSync();
});

// ---------- usage tab -----------------------------------------------------------------

let lastSeries = null, seriesSeq = 0;
let overview = null; // GET /api/overview
let planLimits = null; // GET /api/status, for "63% of weekly limit used" and the subscriptions a credit can come with; null = unknown
let usageAt = 0, jumpToChart = false;

// Who paid has one colour each, on the whole tab: every subscription, every API budget, and
// other API keys. The keys of a budget are darker and lighter steps of its colour. Slot numbers are chosen so that
// neighbours in the chart stay apart for colour-blind readers.
const WHO_SLOTS = { plan: [1, 3, 2, 8], budget: [7, 5, 6], other: [4], key: [] };
let who = {}; // "plan:ID" | "budget:ID" | "other" | "key:NAME" -> slot, remembered between visits
let keyColors = new Map(); // group name in "Subscription or key" -> [colour, position in the table]

function takeSlot(id) {
  if (who[id]) return;
  const taken = new Set(Object.values(who));
  const slot = [...WHO_SLOTS[id.split(":")[0]], 1, 2, 3, 4, 5, 6, 7, 8].find((s) => !taken.has(s));
  if (slot) who[id] = slot;
}
const whoColor = (id) => (who[id] ? `var(--s${who[id]})` : "var(--other)");
const keyStep = (base, i) => (i === 0 ? base : i < 3 ? `color-mix(in srgb, ${base}, var(--${["ink", "surface"][i - 1]}))` : "var(--other)");

function assignColors() {
  const plans = (overview.accounts || []).filter((a) => a.kind === "plan"), budgets = overview.budgets || [];
  const ids = ["other", ...plans.map((a) => "plan:" + a.id), ...budgets.map((b) => "budget:" + b.id)];
  const old = store.get("colors:who", {}), loose = Object.entries(who).filter(([id]) => id.startsWith("key:"));
  who = Object.fromEntries(ids.filter((id) => old[id]).map((id) => [id, old[id]])); // what is gone gives its colour back
  ids.forEach(takeSlot);
  store.set("colors:who", who);
  for (const [id, slot] of loose) if (!Object.values(who).includes(slot)) who[id] = slot; // keys without a known budget keep theirs
  keyColors = new Map(plans.map((a, i) => [a.name, [whoColor("plan:" + a.id), i]]));
  const used = {};
  for (const k of overview.keys || []) {
    const at = budgets.findIndex((b) => b.id === k.budget);
    const owner = k.kind === "external" ? "other" : at >= 0 ? "budget:" + k.budget : null;
    if (!owner) continue; // keyColor gives it a colour of its own
    used[owner] = (used[owner] || 0) + 1;
    keyColors.set(k.name, [keyStep(whoColor(owner), used[owner] - 1), (owner === "other" ? 9e4 : 100 * (at + 1)) + used[owner]]);
  }
}
function keyColor(name) {
  if (keyColors.has(name)) return keyColors.get(name)[0];
  takeSlot("key:" + name);
  return whoColor("key:" + name);
}
// A group in "Subscription or budget" is a row of the accounts table, and looks like it.
const unitIndex = (name) => ((overview && overview.accounts) || []).findIndex((a) => a.name === name);
function unitColor(name) {
  const a = unitIndex(name) >= 0 ? overview.accounts[unitIndex(name)] : null;
  return a ? whoColor({ plan: "plan:" + a.id, budget: a.id }[a.kind] || "other") : keyColor(name);
}
// "Paid by" always stacks in this order.
const SUBSCRIPTION_USE = ["Included usage", "Subscription, other sessions", "Usage credits"];
const budgetIndex = (name) => ((overview && overview.budgets) || []).findIndex((b) => name === `API budget: ${b.name}`);
function billingColor(name) {
  const i = SUBSCRIPTION_USE.indexOf(name), b = budgetIndex(name);
  return i >= 0 ? `var(--s${WHO_SLOTS.plan[i]})` : name === "Other API key" ? whoColor("other") : b >= 0 ? whoColor("budget:" + overview.budgets[b].id) : keyColor(name);
}
function placeOf(dim, name) {
  if (dim === "account") return unitIndex(name) >= 0 ? unitIndex(name) : 8e4;
  if (dim === "key") return keyColors.has(name) ? keyColors.get(name)[1] : 8e4;
  const i = SUBSCRIPTION_USE.indexOf(name), b = budgetIndex(name);
  return i >= 0 ? i : b >= 0 ? 10 + b : name === "Other API key" ? 9e4 : 8e4;
}

const money = (v) => (Math.abs(v) >= 100 ? "$" + Math.round(v).toLocaleString() : usd(v));
const swatch = (color) => el("i", { class: "swatch", style: `background:${color}` });

// --- all accounts

// limitLine is the plan's fullest limit right now, e.g. "63% of weekly limit used".
function limitLine(id) {
  const a = ((planLimits && planLimits.accounts) || []).find((x) => x.id === id);
  if (!a || a.status !== "ok") return null; // old numbers would mislead
  const rows = (a.rows || []).filter((r) => r.type === "bar" && r.id !== "credits" && r.percent !== null && r.percent !== undefined);
  if (!rows.length) return null;
  const r = rows.reduce((x, y) => (y.percent > x.percent ? y : x));
  const name = limitLong(r.label);
  if (a.tool === "codex" && r.id === "7d" && r.percent === 0 && r.detail) {
    return el("span", {},
      el("span", { class: "acct-line", text: `ChatGPT reports ${r.value} of the weekly limit used` }),
      el("span", { class: "acct-line", text: r.detail }));
  }
  const sev = { warning: "warn", critical: "crit" }[r.severity];
  return el("span", { class: "acct-line" }, sev ? icon(sev) : null,
    el("span", { text: r.percent >= 100 ? `${name} used up` : `${r.value} of ${name.replace(/^Weekly/, "weekly")} used` }));
}

// budgetLine says the same about an API budget, e.g. "62% of $500 budget used" or "37% of $200 credit used".
function budgetLine(b) {
  if (!b || b.limit_usd == null) return b ? el("span", { class: "acct-line", text: "No limit" }) : null;
  const sev = { warning: "warn", critical: "crit" }[budgetSeverity(b)];
  const what = `${money(b.limit_usd)} ${isCredit(b) ? "credit" : "budget"}`;
  return el("span", { class: "acct-line" }, sev ? icon(sev) : null,
    el("span", { text: !b.limit_usd ? "Budget is $0" : usedUp(b) ? `${what} used up` : `${percent(b.fraction * 100)} of ${what} used` }));
}

const paidByCredit = (a) => a.kind === "budget" && (overview.budgets || []).some((b) => "budget:" + b.id === a.id && b.kind === "credit");

// paidThisMonth is what a subscription cost on top this month: [amount, how to say it].
// Budgets and other keys need no such line: for them the number in the table is what was paid.
function paidThisMonth(a) {
  const cost = ((a.periods || {}).month || {}).cost_usd || 0;
  if (paidByCredit(a)) return [0, null]; // granted, not paid
  if (a.kind !== "plan") return [cost, null];
  const c = a.usage_credits, v = c ? c.used_usd || 0 : cost;
  return [v, v < 0.01 ? null : c && c.limit_usd ? `${money(v)} of ${money(c.limit_usd)} usage credits` : `${money(v)} of usage credits`];
}

const PERIODS = [["today", "Today"], ["week", "This week"], ["month", "This month"], ["quarter", "This quarter"]];
let accountsShown = "";
function renderAccountTable() {
  const o = overview, accounts = o.accounts || [];
  const sig = JSON.stringify([o.accounts, o.periods, o.budgets, who, planLimits && planLimits.accounts]);
  if (sig === accountsShown) return; // nothing new: keep the text selection
  accountsShown = sig;
  // explicit roles, because on small screens the rows are laid out as grids
  const cells = (periods) => PERIODS.map(([p]) => {
    const t = (periods || {})[p] || {}, v = valueOf(t), n = tokensOf(t);
    return el("td", { role: "cell", class: "num" + (v || n ? "" : " muted") }, usd(v), n ? el("small", { text: `${compact(n)} tokens` }) : null);
  });
  const row = (cls, name, color, paid, limit, periods) => el("tr", { role: "row", class: cls },
    el("th", { role: "rowheader", scope: "row" }, el("span", { class: "acct-name" }, color ? swatch(color) : null, el("span", { text: name })),
      paid ? el("span", { class: "acct-line", text: `Paid this month: ${paid}` }) : null, limit),
    ...cells(periods));
  let paidTotal = 0;
  const rows = accounts.map((a) => {
    const [paid, text] = paidThisMonth(a);
    paidTotal += paid;
    const line = a.kind === "plan" ? limitLine(a.id) : a.kind === "budget" ? budgetLine((o.budgets || []).find((b) => "budget:" + b.id === a.id)) : null;
    return row("", a.name || a.id, whoColor({ plan: "plan:" + a.id, budget: a.id }[a.kind] || "other"), text, line, a.periods);
  });
  const totals = Object.fromEntries(PERIODS.map(([p]) => [p, ((o.periods || {})[p] || {}).total]));
  document.getElementById("account-table").replaceChildren(el("table", { role: "table", class: "acct-table" },
    el("thead", { role: "rowgroup" }, el("tr", { role: "row" }, el("th", { role: "columnheader", scope: "col" }, el("span", { class: "sr-only", text: "Account" })),
      ...PERIODS.map(([p, title]) => el("th", { role: "columnheader", scope: "col", class: "num" }, title, el("small", { text: ((o.periods || {})[p] || {}).label || "" }))))),
    el("tbody", { role: "rowgroup" }, ...rows, row("total", "Total", null, paidTotal >= 0.01 ? money(paidTotal) : null, null, totals))));
}

function renderHistory() {
  const h = overview.history || {};
  const n = (v, one, many) => `${v.toLocaleString()} ${v === 1 ? one : many}`;
  patch("history-note", h.state === "reading"
    ? [el("p", { class: "note" }, icon("info"), el("span", { text: `Still reading older conversations on this PC${h.files_left ? `: ${h.files_left.toLocaleString()} of ${n(h.files || h.files_left, "file", "files")} left` : ""}. These numbers go up until that's done.` }))] : []);
  patch("history-scope", [
    ...withCode(h.state === "off"
      ? "Counts only sessions started with `apx claude` or `apx codex`, because reading other conversations on this PC is turned off."
      : "Counts all Claude Code and Codex sessions on this PC. The apps, the website and other computers only count toward the subscription limits on the Overview tab."),
    h.state !== "off" && h.compressed > 0 ? ` ${n(h.compressed, "older Codex conversation is", "older Codex conversations are")} compressed and can't be read, so ${h.compressed === 1 ? "it isn't" : "they aren't"} counted.` : ""]);
}

// --- limits: every subscription and every budget, as equal blocks

const DAY = 864e5;
const serverNow = () => Date.now() + clockSkew;
const dayText = (t) => new Date(t).toLocaleDateString(undefined, { month: "short", day: "numeric" });
const weekdayText = (t) => new Date(t).toLocaleDateString(undefined, { weekday: "short", month: "short", day: "numeric" });
const hourText = (t) => new Date(t).toLocaleTimeString(undefined, { hour: "numeric" });
const isToday = (t) => new Date(t).toDateString() === new Date(serverNow()).toDateString();
const about = (v) => { const step = v >= 1000 ? 100 : v >= 100 ? 10 : 1; return "$" + (Math.round(v / step) * step).toLocaleString(); };
const percent = (v) => `${Math.round(v)}%`;
const capital = (s) => s[0].toUpperCase() + s.slice(1);
function timeLeft(ms) {
  const [n, unit] = ms >= DAY ? [ms / DAY, "day"] : ms >= 36e5 ? [ms / 36e5, "hour"] : [Math.max(1, ms / 6e4), "minute"];
  return `${Math.floor(n)} ${unit}${Math.floor(n) === 1 ? "" : "s"}`;
}

// A budget is blocked when its amount is used up, or for the reason in `why`.
const isCredit = (b) => b.kind === "credit";
const usedUp = (b) => b.blocked && (!b.why || b.why === "used up");
const onHold = (b) => b.blocked && !usedUp(b); // nobody knows yet what the next credit is
const budgetSeverity = (b) => (usedUp(b) ? "critical" : b.warning && !b.blocked ? "warning" : "normal");
const runningSum = (b) => { let s = 0; return (b.daily || []).map((v) => (s += v || 0)); };

// budgetDates: a month begins at midnight where the local proxy runs, so its dates are taken
// as they are written. A credit is granted and expires at a moment.
function budgetDates(b) {
  const at = (iso) => {
    const d = isCredit(b) ? null : /^(\d+)-(\d+)-(\d+)T00:00:00/.exec(iso);
    return d ? new Date(+d[1], d[2] - 1, +d[3]) : new Date(iso);
  };
  const from = at(b.from), to = at(b.to), day = (i, base = from) => new Date(base.getFullYear(), base.getMonth(), base.getDate() + i);
  const count = Math.max(1, Math.round((day(1, new Date(to - 1)) - day(0)) / DAY)); // calendar days it touches
  return { from: +from, to: +to, day, count, last: day(count - 1), end: (i) => Math.min(+day(i + 1), +to) };
}

function budgetPace(b) {
  if (b.limit_usd === 0) return "Its amount is $0, so its keys can't be used.";
  if (onHold(b)) return `Can't pay now: ${b.why.replace(/\.?$/, ".")}`;
  const dates = budgetDates(b);
  if (b.blocked) {
    const i = runningSum(b).findIndex((v) => v >= b.limit_usd - ((b.credit || {}).reserve_usd || 0) - 0.005);
    return i >= 0 ? `Used up on ${dayText(dates.day(i))}.` : "";
  }
  if (b.runs_out) return isToday(b.runs_out) ? "At this pace it runs out today." : `At this pace it lasts until ${dayText(b.runs_out)}.`;
  return b.projected_usd === null || b.projected_usd === undefined ? "" : `At this pace: about ${about(b.projected_usd)} by ${dayText(dates.last)}.`;
}

// budgetTrack is what drawTrack needs to know about a budget.
const hasTrack = (b) => (b.daily || []).length > 0 && !(onHold(b) && !(b.spent_usd > 0));
function budgetTrack(b) {
  const dates = budgetDates(b), sums = runningSum(b).slice(0, dates.count), n = sums.length, spent = sums[n - 1];
  const now = Math.min(dates.to, Math.max(serverNow(), +dates.day(n - 1), dates.from));
  const goal = !b.blocked && b.projected_usd != null && now < dates.to ? Math.max(b.projected_usd, spent) : null;
  const color = whoColor("budget:" + b.id), limitText = b.limit_usd ? `${isCredit(b) ? "Credit" : "Budget"} ${money(b.limit_usd)}` : "";
  const line = { color, goal, label: money(spent), points: [[dates.from, 0], ...sums.map((v, i) => [Math.min(dates.end(i), now), v])] };
  return {
    key: "budget:" + b.id, title: b.name, about: `Spending from ${b.name} by day`, from: dates.from, to: dates.to, now, limit: b.limit_usd, limitText, lines: [line],
    ticks: [dayText(dates.from), "today", dayText(dates.last)],
    stops: Array.from({ length: goal === null ? n : dates.count }, (_, i) => ({ i, t: i === n - 1 ? now : dates.end(i), text: dayText(dates.day(i)) })),
    read: ({ i, t }) => ({
      rows: i < n ? [[color, usd(sums[i]), "so far"], [null, usd(b.daily[i]), "that day"]] : [[color, `about ${about(valueAt(line, t, dates.to))}`, "at this pace"]] }),
    foot: limitText,
  };
}

function budgetBlock(b) {
  const spenders = (b.by_key || []).filter((k) => k.spent_usd >= 0.01).sort((x, y) => y.spent_usd - x.spent_usd);
  const colorOf = (k) => { const m = (overview.keys || []).find((x) => x.fp === k.id); return keyColor(m ? m.name : k.label); };
  const left = Date.parse(b.to) - serverNow(), what = isCredit(b) ? ["Expires", "Expired"] : ["Resets"];
  const time = onHold(b) ? "" : left > 0 ? `${what[0]} in ${timeLeft(left)}` : what[1] ? `${what[1]} on ${dayText(b.to)}` : "";
  const amount = isCredit(b) && !b.blocked && b.limit_usd ? `${money(b.remaining_usd || 0)} left` : "";
  return {
    id: "budget:" + b.id, name: b.name, badge: isCredit(b) ? "Monthly credit" : "API budget",
    marker: usedUp(b) ? ["crit", "Used up"] : b.blocked ? ["warn", "Not used now"] : b.warning ? ["warn", `Running low${isCredit(b) ? "" : `, ${money(b.remaining_usd || 0)} left`}`] : null,
    parts: [{
      text: [budgetPace(b)], runsOut: b.runs_out, pace: b.blocked ? null : b.pace, time: [time, amount].filter(Boolean).join(" · "),
      list: spenders.length > 1 ? spenders.map((k) => [colorOf(k), k.label || k.id, money(k.spent_usd)]) : [],
      track: hasTrack(b) ? budgetTrack(b) : null }],
  };
}

// "Weekly, all models" -> "All models", "Weekly" -> "Weekly"
const limitShort = (w) => { const s = w.label.replace(/^Weekly,?\s*/, "") || w.label; return capital(s); };
const limitLong = (label) => label.replace(/, all models$/, "").replace(/, /g, " ").replace(/( limit)?$/, " limit"); // "Weekly, Fable" -> "Weekly Fable limit"

function limitPace(w) {
  if (w.id === "7d" && w.used === 0 && w.from) {
    const start = new Date(w.from).toLocaleString(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
    return `Weekly limit reset ${start}.`;
  }
  const full = w.blocked && (w.points || []).find((p) => p.used >= 100);
  if (full && w.measured_from && Date.parse(full.t) <= Date.parse(w.measured_from)) return "Used up."; // an estimate can't say when
  if (full) return isToday(full.t) ? `Used up today at ${hourText(full.t)}.` : `Used up on ${weekdayText(full.t)}.`;
  if (w.blocked) return "Used up.";
  if (w.runs_out) return `At this pace it ${isToday(w.runs_out) ? `runs out today at ${hourText(w.runs_out)}` : `lasts until ${weekdayText(w.runs_out)}`}.`;
  return w.projected === null || w.projected === undefined ? "" : `At this pace it reaches about ${percent(w.projected)} by the reset.`;
}

// limitTrack draws the weekly limits that run over the same time in one chart.
function limitTrack(l, windows, colors, key) {
  const from = Date.parse(windows[0].from), to = Date.parse(windows[0].to), now = Math.min(to, Math.max(from, serverNow())), several = windows.length > 1;
  const lines = windows.map((w, i) => {
    const points = w.points.map((p) => [Math.min(now, Math.max(from, Date.parse(p.t))), p.used]);
    if (points[points.length - 1][0] < now) points.push([now, w.used]);
    return { color: colors[i], name: limitShort(w), points, label: (several ? limitShort(w) + " " : "") + percent(w.used),
      goal: !w.blocked && w.projected != null && now < to ? Math.max(w.projected, w.used) : null, measured: w.measured_from ? Date.parse(w.measured_from) : 0 };
  });
  const last = lines.some((x) => x.goal !== null) ? to : now, stops = [];
  for (let t = from; t <= last; t += DAY / 4) stops.push(t);
  if (!stops.includes(now)) stops.push(now);
  if (!stops.includes(last)) stops.push(last);
  return {
    key, title: l.name, about: `${l.name}, ${windows.map((w) => limitLong(w.label)).join(" and ")}, every six hours`, from, to, now, limit: 100,
    limitText: several ? "Weekly limit" : limitLong(windows[0].label), lines, ticks: [dayText(from), "now", dayText(to)],
    stops: stops.sort((a, b) => a - b).map((t) => ({ t, text: `${weekdayText(t)}, ${hourText(t)}` })),
    read: ({ t }) => ({
      rows: lines.filter((x) => t <= now || x.goal !== null).map((x) => { const v = percent(valueAt(x, t, to)); return [x.color, t > now ? `about ${v}` : v, several ? x.name : "used"]; }),
      note: t > now ? "at this pace" : lines.some((x) => t < x.measured) ? "estimated from your sessions" : "" }),
  };
}

function subscriptionBlock(l) {
  const windows = l.windows || [], id = "plan:" + l.account, colors = windows.map((_, i) => keyStep(whoColor(id), i));
  const groups = []; // of limits that run over the same time
  windows.forEach((w, i) => {
    const near = (a, b) => Math.abs(Date.parse(a) - Date.parse(b)) < 36e5; // two answers about one week differ a little
    const live = (w.points || []).length && w.from && w.to;
    const g = live ? groups.find((x) => x.live && near(x.of[0].from, w.from) && near(x.of[0].to, w.to)) : groups.find((x) => !x.live);
    if (g) { g.of.push(w); g.colors.push(colors[i]); } else groups.push({ live, of: [w], colors: [colors[i]] });
  });
  groups.sort((a, b) => !a.live - !b.live);
  const named = windows.length > 1; // then every sentence says which limit it is about
  const worst = [...windows].sort((a, b) => b.blocked - a.blocked || b.used - a.used)[0];
  const which = named && worst ? limitShort(worst) : "", left = worst ? `${percent(Math.max(0, 100 - worst.used))} left` : "";
  const state = !worst ? "" : worst.blocked ? capital(`${which} used up`.trim()) : worst.warning ? (named ? `${which}: ${left}` : `Running low, ${left}`) : "";
  return {
    id, name: l.name || l.account, badge: l.plan,
    marker: state ? [worst.blocked ? "crit" : "warn", state] : null,
    parts: groups.length ? groups.map((g, i) => {
      if (!g.live) return { text: [groups.length > 1 ? `${g.of.map(limitShort).join(" and ")}: no active week.` : "No active week right now. The next one starts when you use it."] };
      const ms = Date.parse(g.of[0].to) - serverNow();
      const say = (w) => { const s = limitPace(w); return named ? limitShort(w) + (s ? ": " + s[0].toLowerCase() + s.slice(1) : "") : s; };
      return { text: named ? [] : [say(g.of[0])], list: named ? g.of.map((w, j) => [g.colors[j], say(w), null, w.runs_out]) : [],
        runsOut: g.of[0].runs_out, pace: g.of[0].blocked ? null : g.of[0].pace, time: ms > 0 ? `Resets in ${timeLeft(ms)}` : "",
        track: limitTrack(l, g.of, g.colors, `${id}/${i}`) };
    }) : [{ text: ["No numbers for its limits yet."] }],
  };
}

function forecastText(text, ts) {
  if (!ts) return el("span", {}, ...withCode(text));
  const detail = `Estimated to run out ${exact(ts)}`;
  const node = el("time", { class: "forecast", datetime: ts, tabindex: 0, "aria-label": detail, text });
  const show = (e) => showTip(e, () => [el("strong", { text: detail })]);
  node.onpointermove = node.onfocus = show;
  node.onpointerleave = node.onblur = hideTip;
  node.onkeydown = (e) => { if (e.key === "Escape") hideTip(); };
  return node;
}

function paceText(p) {
  const active = `${count(p.sessions, "active session")}`;
  if (!p.per_hour) return p.sessions ? active : "";
  const rate = p.method === "recent" ? `${+p.per_hour.toFixed(2) || "<0.01"}%/h` : `${usd(p.per_hour)}/h`;
  const basis = { recent: "Recent pace", "2h": "Last 2 hours", average: "Longer average" }[p.method];
  return `${basis} · ${rate} · ${active}`;
}

function limitBlock(u) {
  const lines = (p) => [el("div", { class: "limit-text" },
    ...(p.text || []).filter(Boolean).map((s) => el("p", {}, forecastText(s, p.runsOut))),
    (p.list || []).length ? el("ul", { class: "per-key" }, ...p.list.map(([color, name, value, ts]) => el("li", {}, swatch(color), forecastText(name, ts), value ? el("span", { class: "amount", text: value }) : null))) : null,
    p.pace && paceText(p.pace) ? el("p", { class: "pace", text: paceText(p.pace) }) : null,
    p.time ? el("p", { class: "muted", text: p.time }) : null),
    p.track ? el("div", { class: "chart limit-chart", "data-track": p.track.key }) : null];
  return el("section", { class: "limit-block", "data-id": u.id },
    el("div", { class: "acct-head" }, el("h3", {}, swatch(whoColor(u.id)), u.name), u.badge ? el("span", { class: "badge", text: u.badge }) : null,
      u.marker ? el("span", { class: "marker" }, icon(u.marker[0]), el("strong", { text: u.marker[1] })) : null),
    ...u.parts.flatMap(lines));
}

const trackStop = {}; // chart -> the moment the keyboard is on
let limitsShown = "", limitPointer = null; // where the mouse is, to keep the tooltip when the numbers change
function renderLimits() {
  const host = document.getElementById("limit-list"), subs = overview.limits || [];
  const budgets = (overview.budgets || []).filter((b) => (b.keys || []).length);
  const sig = JSON.stringify([subs, budgets, who, host.clientWidth, Math.floor(Date.now() / 6e5)]);
  if (sig === limitsShown) return; // nothing new: keep focus and tooltip
  limitsShown = sig;
  const units = [...subs.map(subscriptionBlock), ...budgets.map(budgetBlock)], tracks = units.flatMap((u) => u.parts.map((p) => p.track).filter(Boolean));
  const active = document.activeElement && document.activeElement.dataset.track, pointer = limitPointer;
  host.replaceChildren(...(units.length ? units.map(limitBlock) : [el("p", { class: "muted", text: "No subscriptions or API keys yet, so there is nothing to track. Add a key on the API Keys tab." })]));
  const charts = [...host.querySelectorAll(".limit-chart")], chart = (key) => charts.find((n) => n.dataset.track === key);
  for (const n of charts) drawTrack(n, tracks.find((t) => t.key === n.dataset.track));
  const focused = active && chart(active), hovered = pointer && chart(pointer.key);
  if (focused) focused.focus({ preventScroll: true });
  if (focused && hovered) focused.onblur(); // one tooltip: the mouse's
  if (hovered) hovered.onpointermove(pointer);
  host.style.setProperty("--rows", 1 + 2 * Math.max(1, ...units.map((u) => u.parts.length))); // the heading, then a text and a chart per part
  const estimated = tracks.some((t) => t.lines.some((x) => x.measured));
  document.getElementById("limit-sub").textContent = "Dotted lines show what happens if the current pace continues. Active sessions had requests in the last 30 minutes. Hover or focus an estimate for local time." + (estimated ? " Lighter segments are estimates from your sessions." : "");
  const tables = [subscriptionTable(tracks.filter((t) => t.key.startsWith("plan:"))), budgetTable(budgets.filter(hasTrack))].filter(Boolean);
  document.getElementById("limit-tableview").hidden = !tables.length;
  document.getElementById("limit-tables").replaceChildren(...tables.map((t) => el("div", { class: "scroll" }, t)));
}

// The same numbers as tables: the newest day first, and only days that a limit or budget covers.
function daysBetween(from, to) {
  const days = [];
  for (let d = new Date(from); d <= to; d = new Date(d.getFullYear(), d.getMonth(), d.getDate() + 1)) days.unshift(new Date(d.getFullYear(), d.getMonth(), d.getDate()));
  return days;
}
function subscriptionTable(tracks) {
  if (!tracks.length) return null;
  const cols = tracks.flatMap((t) => t.lines.map((line) => ({ t, line }))), num = (text) => el("td", { class: "num", text });
  const at = ({ t, line }, day) => {
    const end = Math.min(+new Date(day.getFullYear(), day.getMonth(), day.getDate() + 1), t.now);
    return end <= t.from || +day > t.now ? "" : (end < line.measured ? "about " : "") + percent(valueAt(line, end, t.to));
  };
  return el("table", {}, el("caption", { text: "Subscriptions: how much was used at the end of each day" }),
    el("thead", {}, el("tr", {}, el("th", { text: "Day" }), ...cols.map(({ t, line }) => el("th", { class: "num", text: `${t.title}, ${line.name.toLowerCase() === "weekly" ? "weekly" : line.name.replace(/^All/, "all")}` })))),
    el("tbody", {}, cols.some((c) => c.line.goal !== null) ? el("tr", {}, el("td", { text: "At the reset, at this pace" }), ...cols.map((c) => num(c.line.goal === null ? "" : `about ${percent(c.line.goal)}`))) : null,
      ...daysBetween(Math.min(...tracks.map((t) => t.from)), Math.max(...tracks.map((t) => t.now))).map((d) => el("tr", {}, el("td", { text: weekdayText(d) }), ...cols.map((c) => num(at(c, d)))))));
}
function budgetTable(budgets) {
  if (!budgets.length) return null;
  const cols = budgets.map((b) => ({ b, dates: budgetDates(b), sums: runningSum(b) })), num = (text) => el("td", { class: "num", text });
  const pace = ({ b, dates }) => (b.projected_usd == null || b.blocked ? "" : `about ${about(b.projected_usd)} by ${dayText(dates.last)}`);
  const first = Math.min(...cols.map((c) => c.dates.from)), last = Math.max(...cols.map((c) => +c.dates.day(c.sums.length - 1)));
  return el("table", {}, el("caption", { text: "API budgets: what was spent" }),
    el("thead", {}, el("tr", {}, el("th", { rowspan: 2, text: "Day" }), ...budgets.map((b) => el("th", { class: "num", colspan: 2, text: b.limit_usd == null ? b.name : `${b.name}, ${money(b.limit_usd)}` }))),
      el("tr", {}, ...budgets.flatMap(() => [el("th", { class: "num", text: "That day" }), el("th", { class: "num", text: "So far" })]))),
    el("tbody", {}, cols.some(pace) ? el("tr", {}, el("td", { text: "At this pace" }), ...cols.flatMap((c) => [el("td"), num(pace(c))])) : null,
      ...daysBetween(first, last).map((d) => el("tr", {}, el("td", { text: dayText(d) }), ...cols.flatMap(({ b, dates, sums }) => {
        const i = Math.round((d - dates.day(0)) / DAY), has = i >= 0 && i < sums.length;
        return [num(has ? usd(b.daily[i]) : ""), num(has ? usd(sums[i]) : "")];
      })))));
}

// valueAt reads a line at a moment: between its points, or on the pace after the last one.
function valueAt(line, t, to) {
  const p = line.points, [endT, endV] = p[p.length - 1];
  if (t >= endT) return line.goal === null || to <= endT ? endV : endV + ((line.goal - endV) * (t - endT)) / (to - endT);
  const i = p.findIndex(([x]) => x > t);
  if (i <= 0) return p[0][1];
  const [[t0, v0], [t1, v1]] = [p[i - 1], p[i]];
  return v0 + ((v1 - v0) * (t - t0)) / (t1 - t0);
}

// drawTrack draws one chart: each line up to now, its pace until the end, and the limit.
function drawTrack(host, k) {
  const W = Math.max(240, host.clientWidth), H = 136, m = { l: 6, r: 8, t: 20, b: 20 }, limit = k.limit;
  const ends = k.lines.map((line) => line.points[line.points.length - 1][1]), most = Math.max(...ends);
  const goals = k.lines.map((line) => line.goal).filter((g) => g !== null);
  // a pace far beyond the limit would flatten everything else, so it may leave at the top
  const top = Math.max((limit || 0) * 1.06, most * 1.06, goals.length ? Math.min(Math.max(...goals), limit ? Math.max(limit * 1.35, most * 1.2) : Infinity) : 0, 0.01);
  const x = (t) => m.l + ((W - m.l - m.r) * (t - k.from)) / (k.to - k.from), y = (v) => H - m.b - ((H - m.t - m.b) * v) / top;
  const svg = sv("svg", { viewBox: `0 0 ${W} ${H}`, height: H, "aria-hidden": "true" });
  const text = (at, py, anchor, s, cls = "tick") => { const t = sv("text", { class: cls, x: at, y: py, "text-anchor": anchor }); t.textContent = s; svg.append(t); };
  const path = (points) => points.map(([t, v], i) => `${i ? "L" : "M"}${x(t).toFixed(1)},${y(v).toFixed(1)}`).join("");
  const boxes = []; // taken by text. New text goes where it covers the least.
  const cost = ([x0, y0, x1, y1]) => {
    let c = (x0 < 0 || x1 > W || y0 < 0 || y1 > y(0) ? 100 : 0) + (limit && y(limit) > y0 && y(limit) < y1 ? 8 : 0);
    for (const b of boxes) if (x0 < b[2] && x1 > b[0] && y0 < b[3] && y1 > b[1]) c += 20;
    for (const line of k.lines) for (let px = x0; px <= x1; px += 4) {
      const t = k.from + ((px - m.l) * (k.to - k.from)) / (W - m.l - m.r);
      if (t < k.from || t > k.to || (t > k.now && line.goal === null)) continue;
      const py = y(valueAt(line, t, k.to));
      if (py > y0 - 2 && py < y1 + 2) c += 1;
    }
    for (const line of k.lines) if (Math.abs(x(k.now) - (x0 + x1) / 2) < (x1 - x0) / 2 + 5) { const cy = y(line.points[line.points.length - 1][1]); if (cy > y0 - 5 && cy < y1 + 5) c += 10; }
    return c;
  };
  svg.append(sv("line", { class: "baseline", x1: m.l, x2: W - m.r, y1: y(0), y2: y(0) }));
  if (limit) {
    svg.append(sv("line", { class: "limit-mark", x1: m.l, x2: W - m.r, y1: y(limit), y2: y(limit) }));
    const w = k.limitText.length * 6, box = (x0) => [x0, y(limit) - 16, x0 + w, y(limit) - 4], [left, right] = [box(m.l), box(W - m.r - w)];
    const atRight = cost(right) < cost(left);
    text(atRight ? W - m.r : m.l, y(limit) - 6, atRight ? "end" : "start", k.limitText);
    boxes.push(atRight ? right : left);
  }
  for (const line of k.lines) {
    const p = line.points, [endT, endV] = p[p.length - 1];
    if (k.lines.length === 1) svg.append(sv("path", { d: `${path(p)}V${y(0)}H${x(p[0][0])}Z`, fill: line.color, "fill-opacity": 0.1 }));
    if (line.goal !== null) {
      const part = line.goal > top ? (top - endV) / (line.goal - endV) : 1;
      svg.append(sv("path", { class: "pace-line", stroke: line.color, d: path([[endT, endV], [endT + (k.to - endT) * part, endV + (line.goal - endV) * part]]) }));
    }
    const cut = line.measured ? p.findIndex(([t]) => t >= line.measured) : 0; // the first point that was reported
    if (cut > 0) svg.append(sv("path", { class: "spend-line estimated", stroke: line.color, d: path(p.slice(0, cut + 1)) }));
    svg.append(sv("path", { class: "spend-line", stroke: line.color, d: path(p.slice(Math.max(0, cut))) }));
  }
  for (const line of k.lines) svg.append(sv("circle", { class: "dot", cx: x(k.now), cy: y(line.points[line.points.length - 1][1]), r: 4.5, fill: line.color }));

  // each value beside its dot
  for (const line of [...k.lines].sort((a, b) => b.points[b.points.length - 1][1] - a.points[a.points.length - 1][1])) {
    const cx = x(k.now), cy = y(line.points[line.points.length - 1][1]), w = line.label.length * 7;
    const spots = [[9, 16, "start"], [-4, -9, "end"], [4, 22, "end"], [4, 30, "end"], [4, 40, "end"], [-4, -20, "end"], [9, 28, "start"], [9, -7, "start"], [9, -21, "start"], [9, -35, "start"]]
      .map(([dx, dy, anchor]) => ({ at: cx + dx, py: cy + dy, anchor, box: anchor === "start" ? [cx + dx, cy + dy - 11, cx + dx + w, cy + dy + 2] : [cx + dx - w, cy + dy - 11, cx + dx, cy + dy + 2] }));
    const best = spots.reduce((a, b) => (cost(b.box) < cost(a.box) ? b : a));
    boxes.push(best.box);
    text(best.at, best.py, best.anchor, line.label, "now");
  }
  const [first, here, last] = k.ticks;
  if (x(k.now) - m.l > 72) text(m.l, H - 5, "start", first);
  if (W - m.r - x(k.now) > 72) text(W - m.r, H - 5, "end", last);
  text(Math.min(W - m.r - 16, Math.max(m.l + 16, x(k.now))), H - 5, "middle", here);

  const hair = sv("line", { class: "crosshair", y1: m.t, y2: y(0), visibility: "hidden" });
  const dots = k.lines.map((line) => sv("circle", { class: "dot", r: 4.5, fill: line.color, visibility: "hidden" }));
  svg.append(hair, ...dots);
  host.replaceChildren(svg);

  // one stop for the keyboard: the arrow keys walk through the days, or a few hours at a time
  const stops = k.stops, nowStop = stops.findIndex((s) => s.t >= k.now);
  const nearest = (t) => stops.reduce((best, s, i) => (Math.abs(s.t - t) < Math.abs(stops[best].t - t) ? i : best), 0);
  let on = trackStop[k.key] === undefined ? nowStop : nearest(trackStop[k.key]);
  const setStop = (i) => {
    const { rows, note } = k.read(stops[i]);
    on = i;
    host.setAttribute("aria-valuenow", i + 1);
    host.setAttribute("aria-valuetext", `${stops[i].text}: ${rows.map(([, value, what]) => `${value} ${what}`).join(", ")}${note ? `, ${note}` : ""}`);
  };
  for (const [name, v] of Object.entries({ role: "slider", tabindex: 0, "aria-label": k.about, "aria-valuemin": 1, "aria-valuemax": stops.length })) host.setAttribute(name, v);
  setStop(Math.max(0, on));
  const show = (i, evt) => {
    const { t, text: head } = stops[i], { rows, note } = k.read(stops[i]), foot = note || k.foot, box = host.getBoundingClientRect();
    for (const a of ["x1", "x2"]) hair.setAttribute(a, x(t));
    hair.setAttribute("visibility", "visible");
    let high = y(0);
    k.lines.forEach((line, j) => {
      const v = valueAt(line, t, k.to), seen = v <= top && (t <= k.now || line.goal !== null);
      dots[j].setAttribute("cx", x(t));
      dots[j].setAttribute("cy", y(Math.min(v, top)));
      dots[j].setAttribute("visibility", seen ? "visible" : "hidden");
      high = Math.min(high, y(Math.min(v, top)));
    });
    showTip(evt || { clientX: box.left + (x(t) * box.width) / W, clientY: box.top + (high * box.height) / H }, () => [
      el("div", { class: "t-head", text: `${k.title} · ${head}` }),
      ...rows.map(([color, value, what]) => el("div", { class: "t-row" }, el("i", color ? { class: "key", style: `background:${color}` } : {}), el("b", { text: value }), el("span", { text: what }))),
      foot ? el("div", { class: "t-foot", text: capital(foot) }) : ""]);
  };
  const hide = () => { hideTip(); for (const e of [hair, ...dots]) e.setAttribute("visibility", "hidden"); };
  host.onpointermove = host.onpointerdown = (e) => {
    limitPointer = { key: k.key, clientX: e.clientX, clientY: e.clientY };
    const box = host.getBoundingClientRect(), px = ((e.clientX - box.left) * W) / box.width;
    show(nearest(k.from + ((px - m.l) * (k.to - k.from)) / (W - m.l - m.r)), limitPointer);
  };
  host.onpointerleave = () => { limitPointer = null; hide(); };
  host.onblur = hide;
  host.onfocus = () => { if (host.matches(":focus-visible")) show(on); };
  host.onkeydown = (e) => {
    const i = { ArrowRight: on + 1, ArrowUp: on + 1, ArrowLeft: on - 1, ArrowDown: on - 1, Home: 0, End: stops.length - 1 }[e.key];
    if (e.key === "Escape") hide();
    if (i === undefined) return;
    e.preventDefault();
    setStop(Math.min(stops.length - 1, Math.max(0, i)));
    trackStop[k.key] = stops[on].t;
    show(on);
  };
}
document.getElementById("edit-budgets").addEventListener("click", () => setTab("keys"));

// --- the chart and its filters

function keyQS() { return state.key ? "&key=" + encodeURIComponent(state.key) : ""; }

function renderKeyFilter() {
  const sel = document.getElementById("keyfilter");
  sel.replaceChildren(el("option", { value: "", text: "All keys" }),
    ...keyOptions.map((k) => el("option", { value: k.fp, text: keyName(k.name), selected: k.fp === state.key })));
  if (state.key && !keyOptions.some((k) => k.fp === state.key)) sel.append(el("option", { value: state.key, text: "#" + state.key, selected: true }));
}

function filterKey(fp) {
  state.key = fp || "";
  store.set("key", state.key);
  if (state.tab === "usage") { loadSeries(); return; }
  jumpToChart = true; // the filter only changes the chart, which is below the accounts and limits
  setTab("usage");
}

function renderOverview() {
  const o = overview;
  keyOptions = o.keys || [];
  assignColors();
  renderKeyFilter();
  renderAccountTable();
  renderHistory();
  renderLimits();
  const warn = [];
  for (const b of o.budgets || []) {
    if (b.limit_usd == null || !(b.keys || []).length) continue;
    if (!b.limit_usd) warn.push(["crit", `The API budget ${b.name} is $0, so its keys won't be used until you raise it.`]);
    else if (b.blocked && !usedUp(b)) warn.push(`The ${isCredit(b) ? "monthly credit" : "API budget"} ${b.name} can't pay now: ${b.why.replace(/\.?$/, ".")}`);
    else if (isCredit(b) && b.blocked) warn.push(["crit", `The monthly credit ${b.name} is used up (${usd(b.spent_usd)} of ${usd(b.limit_usd)}). Its keys won't be used until ${dayText(b.to)}.`]);
    else if (isCredit(b) && b.warning) warn.push(`${percent(b.fraction * 100)} of the monthly credit ${b.name} is used (${usd(b.remaining_usd)} left). It expires on ${dayText(b.to)}.`);
    else if (b.blocked) warn.push(["crit", `The API budget ${b.name} is used up (${usd(b.spent_usd)} of ${usd(b.limit_usd)}). Its keys won't be used until next month, or until you raise it.`]);
    else if (b.warning) warn.push(`${percent(b.fraction * 100)} of the API budget ${b.name} is used (${usd(b.remaining_usd)} left).`);
  }
  if (o.keystore_error) warn.push(`Your last change to the keys file isn't used because it has a mistake: ${o.keystore_error}`);
  if (o.unpriced && o.unpriced.length) warn.push(`No price yet for ${o.unpriced.map((u) => u.model).join(", ")}, so its cost is an estimate for now. See Pricing.`);
  if (o.pricing && o.pricing.pending) warn.push(`Price update ${o.pricing.pending.tag} is waiting for your OK. See Pricing.`);
  if (o.pricing && o.pricing.warnings && o.pricing.warnings.length) warn.push(...o.pricing.warnings);
  if (state.tab === "usage") banner(...warn);
}

const keysOnly = () => state.managed && state.by !== "billing";
const dimName = (dim) => document.querySelector(`#by option[value="${dim}"]`).textContent;
const groupName = (dim, name) => (dim === "key" ? keyName(name) : name);
const dimPhrase = (dim) => (dim === "billing" ? "what paid" : dimName(dim).toLowerCase());

function syncControls() {
  for (const b of document.querySelectorAll("#period button")) b.setAttribute("aria-pressed", String(b.dataset.v === state.period));
  document.getElementById("by").value = state.by;
  for (const b of document.querySelectorAll("#measure button")) b.setAttribute("aria-pressed", String(b.dataset.v === state.measure));
  const managed = document.getElementById("managed");
  managed.disabled = state.by === "billing"; // "Paid by" compares keys with subscriptions, so it needs both
  managed.checked = keysOnly();
  document.getElementById("managed-label").title = managed.disabled ? "“Paid by” always shows everything." : "";
  const range = document.getElementById("range");
  const n = state.range || state.n[state.period] || DEFAULT_N[state.period];
  range.replaceChildren(...RANGES[state.period].map((v) => el("option", { value: v, text: `Last ${v} ${state.period}s`, selected: v === n })),
    ...Object.entries(DATE_RANGES).map(([v, text]) => el("option", { value: v, text, selected: v === n })));
}

async function fetchSeries() {
  const n = state.n[state.period] || DEFAULT_N[state.period], seq = ++seriesSeq;
  const range = state.range ? "range=" + state.range : "n=" + n;
  const d = await api(`/api/series?period=${state.period}&${range}&by=${state.by}&managed=${keysOnly() ? 1 : 0}` + keyQS());
  if (seq === seriesSeq) lastSeries = d; // a slow answer to an earlier choice is dropped
}
async function loadSeries() {
  try { await fetchSeries(); renderSeries(); }
  catch (e) { if (state.tab === "usage") banner(`Not updating: ${unreachable(e)}.`); }
}
function renderSeries() {
  if (!lastSeries) return;
  renderChart();
  renderSeriesTable();
  renderBreakdown();
}

async function loadUsage() {
  usageAt = Date.now();
  syncControls();
  const series = fetchSeries();
  series.catch(() => {}); // awaited below; the overview may fail first
  fetchStatus("/api/status").then(() => statusDoc, () => null).then((d) => { planLimits = d; if (overview && state.tab === "usage") renderAccountTable(); });
  try {
    overview = await api("/api/overview");
    if (state.tab !== "usage") return; // hidden: there is no width to draw into
    renderOverview();
    await series;
    renderSeries();
    if (jumpToChart) document.getElementById("usage-chart").scrollIntoView();
  } catch (e) {
    if (state.tab !== "usage") return;
    banner(`Not updating: ${unreachable(e)}.`);
    if (!overview) for (const id of ["account-table", "limit-list"]) patch(id, [el("p", { class: "muted", text: "Nothing to show yet." })]);
  }
  jumpToChart = false;
}

document.getElementById("period").addEventListener("click", (e) => {
  if (!e.target.dataset.v) return;
  state.period = e.target.dataset.v; store.set("period", state.period); syncControls(); loadSeries();
});
document.getElementById("by").addEventListener("change", (e) => { state.by = e.target.value; store.set("by", state.by); syncControls(); loadSeries(); });
document.getElementById("measure").addEventListener("click", (e) => {
  if (!e.target.dataset.v) return;
  state.measure = e.target.dataset.v; syncControls(); if (lastSeries) renderSeries();
});
document.getElementById("range").addEventListener("change", (e) => {
  const value = e.target.value;
  // Calendar ranges stay fixed when switching between daily, weekly and other buckets.
  state.range = DATE_RANGES[value] ? value : "";
  store.set("range", state.range);
  if (!state.range) {
    state.n[state.period] = +value;
    store.set("n", state.n);
  }
  loadSeries();
});
document.getElementById("managed").addEventListener("change", (e) => { state.managed = e.target.checked; store.set("managed", state.managed); loadSeries(); });
document.getElementById("keyfilter").addEventListener("change", (e) => filterKey(e.target.value));

function seriesNames() {
  const groups = lastSeries.groups.filter((g) => measured(g) > 0).sort((a, b) => measured(b) - measured(a));
  const top = groups.slice(0, MAX_SERIES).map((g) => g.name), dim = lastSeries.by;
  if (["account", "key", "billing"].includes(dim)) top.sort((a, b) => placeOf(dim, a) - placeOf(dim, b)); // in the order of the accounts table
  const other = groups.length > MAX_SERIES;
  return { top, other, names: other ? [...top, "Other"] : top };
}

function bucketValue(b, name, top) {
  if (name !== "Other") return b.by[name] ? measured(b.by[name]) : 0;
  let v = 0;
  for (const [k, t] of Object.entries(b.by)) if (!top.includes(k)) v += measured(t);
  return v;
}

function niceStep(max, ticks = 4) {
  const raw = max / ticks;
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  const r = raw / mag;
  return (r <= 1 ? 1 : r <= 2 ? 2 : r <= 2.5 ? 2.5 : r <= 5 ? 5 : 10) * mag;
}

// Quarters follow the fiscal year (CAP_FISCAL_START_MONTH). Only worth a word when that isn't January.
const fiscalStart = () => overview?.fiscal_start_month || 1;
function fiscalNote() {
  const month = (i, form) => new Date(2026, i, 1).toLocaleDateString("en-US", { month: form }), m = fiscalStart() - 1;
  return m ? ` · fiscal quarters start in ${month(m, "long")} (Q1 = ${month(m, "short")}–${month(m + 2, "short")})` : "";
}

function renderChart() {
  if (!lastSeries) return;
  const host = document.getElementById("chart");
  const { top, names } = seriesNames();
  const dim = lastSeries.by;
  const periodWord = lastSeries.period === "quarter" && fiscalStart() !== 1 ? "fiscal quarter" : lastSeries.period;
  const byValue = state.measure === "value";
  const total = sumOf(lastSeries.buckets.map((b) => b.total));
  const plan = planValue(total);
  // someone who asks for value or "Paid by" is looking for plan usage: say when there is none
  const wantsPlan = byValue || dim === "billing";
  const noPlanNote = !wantsPlan || !total.value_usd ? "" : keysOnly() ? " · your subscriptions are hidden by “Only API keys”" : " · nothing used on your subscriptions yet";
  document.getElementById("chart-title").textContent = byValue ? `Value per ${periodWord} at API prices` : `Spend per ${periodWord}`;
  const keySel = state.key ? keyOptions.find((k) => k.fp === state.key) : null;
  document.getElementById("chart-sub").textContent =
    (keySel ? `${keyName(keySel.name)} · ` : "") + `${usd(measured(total))} · ${rangeText(lastSeries)} · by ${dimPhrase(dim)}` +
    (!plan ? noPlanNote : byValue ? ` · cost ${usd(total.cost_usd)}` : ` · plus ${planText(plan)}`) +
    (lastSeries.period === "quarter" ? fiscalNote() : "");

  patch("chart-note", dim === "billing" && groupsHave("Subscription, other sessions")
    ? withCode("“Subscription, other sessions” is usage from plain `claude` and `codex`. Usage credits may have paid for part of it, but their logs don't say.") : []);

  const legend = document.getElementById("legend");
  legend.replaceChildren(...(names.length > 1 ? names.map((n) => el("span", {}, el("i", { class: "swatch", style: `background:${colorFor(dim, n)}` }), groupName(dim, n))) : []));

  const W = Math.max(320, host.clientWidth), H = 260;
  const m = { l: 56, r: 8, t: 16, b: 28 };
  const iw = W - m.l - m.r, ih = H - m.t - m.b;
  const svg = sv("svg", { viewBox: `0 0 ${W} ${H}`, height: H, role: "img", "aria-label": byValue ? "Stacked bar chart of usage value at API prices" : "Stacked bar chart of spend" });
  const buckets = lastSeries.buckets;
  const maxV = Math.max(0, ...buckets.map((b) => measured(b.total)));
  if (maxV <= 0) {
    svg.append(sv("line", { class: "baseline", x1: m.l, x2: W - m.r, y1: m.t + ih, y2: m.t + ih }));
    const lines = plan ? ["No spend in this range.", planText(plan) + ".", "Choose Value above to see it."]
      : [`No ${byValue ? "usage" : "spend"} ${keysOnly() ? "with your saved API keys " : ""}in this range yet${wantsPlan && !keysOnly() ? "." : ""}`,
        ...(wantsPlan && !keysOnly() ? ["It shows up here after you use Claude Code or Codex."] : [])];
    lines.forEach((line, i) => {
      const t = sv("text", { class: "empty", x: W / 2, y: m.t + ih / 2 + (i - (lines.length - 1) / 2) * 20, "text-anchor": "middle" });
      t.textContent = line;
      svg.append(t);
    });
    host.replaceChildren(svg);
    return;
  }
  const step = niceStep(maxV);
  const yMax = Math.ceil(maxV / step) * step;
  const y = (v) => m.t + ih - (v / yMax) * ih;
  for (let v = 0; v <= yMax + 1e-9; v += step) {
    svg.append(sv("line", { class: v === 0 ? "baseline" : "grid", x1: m.l, x2: W - m.r, y1: y(v), y2: y(v) }));
    const t = sv("text", { class: "tick", x: m.l - 8, y: y(v) + 4, "text-anchor": "end" });
    t.textContent = usd(v).replace(/\.00$/, "");
    svg.append(t);
  }
  const band = iw / buckets.length;
  const bw = Math.min(24, band * (band < 5 ? 0.9 : 0.62));
  const labelEvery = Math.ceil(buckets.length / Math.max(1, Math.floor(iw / 64)));
  buckets.forEach((b, i) => {
    const cx = m.l + band * i + band / 2;
    const x0 = cx - bw / 2;
    // stacked segments from the baseline up; 2px surface gap between segments
    const segs = names.map((n) => ({ n, v: bucketValue(b, n, top) })).filter((s) => s.v > 0);
    let acc = 0;
    segs.forEach((s, j) => {
      const yTop = y(acc + s.v), yBot = y(acc);
      acc += s.v;
      let h = yBot - yTop;
      const isTop = j === segs.length - 1;
      const gap = j > 0 && h > 3 ? 2 : 0;
      h -= gap;
      if (h <= 0.3) return;
      const fill = colorFor(dim, s.n);
      if (isTop && h > 4) {
        const r = Math.min(4, bw / 2, h);
        const yb = yTop + h;
        svg.append(sv("path", { fill, d: `M${x0},${yb} V${yTop + r} Q${x0},${yTop} ${x0 + r},${yTop} H${x0 + bw - r} Q${x0 + bw},${yTop} ${x0 + bw},${yTop + r} V${yb} Z` }));
      } else {
        svg.append(sv("rect", { fill, x: x0, y: yTop, width: bw, height: h }));
      }
    });
    // anchor label spacing on the newest bucket so it is always labeled without collisions
    if ((buckets.length - 1 - i) % labelEvery === 0) {
      const t = sv("text", { class: "tick", x: Math.min(cx, W - 29), y: H - 8, "text-anchor": "middle" });
      t.textContent = shortLabel(b, lastSeries.period);
      svg.append(t);
    }
    // whole column is the hit target; tooltip lists every series in the bucket
    const hit = sv("rect", { class: "band", x: m.l + band * i, y: m.t, width: band, height: ih, tabindex: 0, "aria-label": `${b.label}: ${usd(measured(b.total))}` });
    const build = () => {
      const rows = names.map((n) => ({ n, v: bucketValue(b, n, top) })).filter((s) => s.v > 0).sort((a, c) => c.v - a.v);
      return [
        el("div", { class: "t-head", text: b.label }),
        ...rows.map((s) => el("div", { class: "t-row" }, el("i", { class: "key", style: `background:${colorFor(dim, s.n)}` }), el("b", { text: usd(s.v) }), el("span", { text: groupName(dim, s.n) }))),
        el("div", { class: "t-foot" }, `Total ${usd(measured(b.total))} · ${b.total.requests.toLocaleString()} requests · ${compact(tokensOf(b.total))} tokens`,
          planValue(b.total) ? el("div", { text: byValue ? `Cost ${usd(b.total.cost_usd)}` : "+ " + planText(planValue(b.total)) }) : null),
      ];
    };
    hit.addEventListener("pointermove", (e) => showTip(e, build));
    hit.addEventListener("pointerleave", hideTip);
    hit.addEventListener("focus", (e) => showTip(e, build));
    hit.addEventListener("blur", hideTip);
    svg.append(hit);
  });
  host.replaceChildren(svg);
}

function shortLabel(b, period) {
  if (period === "year") return b.key;
  const d = new Date(b.start);
  if (period === "day" || period === "week") return d.toLocaleDateString(undefined, { month: "short", day: "numeric" });
  if (period === "month") return d.toLocaleDateString(undefined, { month: "short", year: "2-digit" });
  return b.key.replace(/^(\d{4})-\d\d-(Q\d)$/, "$2 '$1").replace(/'20(\d\d)/, "'$1");
}

const groupsHave = (name) => lastSeries.groups.some((g) => g.name === name);
const showsPlan = () => lastSeries.groups.some((g) => planValue(g) > 0);
function totalsCells(t) {
  return [
    el("td", { class: "num", text: usd(t.cost_usd) }),
    showsPlan() ? el("td", { class: "num", text: usd(valueOf(t)) }) : null,
    el("td", { class: "num", text: t.requests.toLocaleString() }),
    el("td", { class: "num", text: compact(t.input_tokens) }),
    el("td", { class: "num", text: compact(t.cache_read_tokens) }),
    el("td", { class: "num", text: compact(t.cache_write_tokens) }),
    el("td", { class: "num", text: compact(t.output_tokens) }),
  ];
}
const totalsHead = () => ["Cost", ...(showsPlan() ? ["At API prices"] : []), "Requests", "Input", "Cache read", "Cache write", "Output"].map((h) => el("th", { class: "num", text: h }));

function renderSeriesTable() {
  const rows = [...lastSeries.buckets].reverse().filter((b) => b.total.requests > 0);
  const table = el("table", {},
    el("thead", {}, el("tr", {}, el("th", { text: "Period" }), ...totalsHead())),
    el("tbody", {}, ...rows.map((b) => el("tr", {}, el("td", { text: b.label }), ...totalsCells(b.total)))));
  document.getElementById("series-table").replaceChildren(rows.length ? table : el("p", { class: "muted", text: "No usage in this range." }));
}

function renderBreakdown() {
  const dimLabel = dimName(lastSeries.by);
  document.getElementById("breakdown-title").textContent = `${state.measure === "value" ? "Value" : "Cost"} by ${dimPhrase(lastSeries.by)} · ${rangeText(lastSeries)}`;
  const groups = [...lastSeries.groups].sort((a, b) => measured(b) - measured(a) || valueOf(b) - valueOf(a));
  const total = groups.reduce((s, g) => s + measured(g), 0);
  const { top } = seriesNames();
  const table = el("table", {},
    el("thead", {}, el("tr", {}, el("th", { text: dimLabel }), el("th", { class: "num", text: "Share" }), ...totalsHead(), el("th", { class: "num", text: "Reasoning" }))),
    el("tbody", {}, ...groups.map((g) => el("tr", {},
      el("td", {}, el("i", { class: "swatch", style: !measured(g) ? "visibility:hidden" : `background:${top.includes(g.name) ? colorFor(lastSeries.by, g.name) : "var(--other)"}` }), groupName(lastSeries.by, g.name)),
      el("td", { class: "num", text: total ? `${((measured(g) / total) * 100).toFixed(1)}%` : "–" }),
      ...totalsCells(g),
      el("td", { class: "num", text: compact(g.reasoning_tokens) })))));
  document.getElementById("breakdown").replaceChildren(groups.length ? table : el("p", { class: "muted", text: "No usage in this range." }));
}

let resizeTimer;
addEventListener("resize", () => { clearTimeout(resizeTimer); resizeTimer = setTimeout(() => { if (state.tab !== "usage") return; renderChart(); if (overview) renderLimits(); }, 120); });

// ---------- requests tab ----------------------------------------------------------------

// The server names what paid like the "Paid by" grouping does.
function paidBy(r) {
  if (r.paid_by) return r.paid_by;
  if (r.billing === "included") return "Included usage";
  if (r.billing === "extra") return "Usage credits";
  return r.managed ? "API budget" : "Other API key";
}
const refused = (r) => r.status >= 400 && !valueOf(r); // nothing was used, so nothing paid
function costCell(r) {
  if (!r.model || (r.billing === "included" && refused(r))) return el("td", { class: "num" });
  if (r.priced && !valueOf(r) && r.price_note) return el("td", { class: "num", text: usd(0), title: r.price_note });
  if (r.billing !== "included") return el("td", { class: "num", text: usd(r.cost_usd) });
  return el("td", { class: "num" }, el("span", { class: "muted", title: r.value_usd ? `Worth ${usd(r.value_usd)} at API prices` : "No price yet for this model", text: "included" }));
}

let oldestID = 0;
async function loadRequests(reset) {
  const host = document.getElementById("request-list");
  if (reset) { oldestID = 0; host.replaceChildren(); }
  let data;
  try { data = await api(`/api/requests?limit=200${oldestID ? "&before=" + oldestID : ""}`); } catch (e) { banner(`Can't show your requests: ${unreachable(e)}.`); return; }
  let table = host.querySelector("table");
  if (!table) {
    table = el("table", {}, el("thead", {}, el("tr", {}, ...["Time", "Tool", "Subscription or key", "Paid by", "Model", "Input", "Cache read", "Cache write", "Output", "Cost", "Status", "Took (ms)", "Project", "Note"].map((h, i) => el("th", { class: i >= 5 && i <= 11 ? "num" : "", text: h })))), el("tbody"));
    host.append(table);
  }
  const tb = table.querySelector("tbody");
  const rows = data.requests || [];
  if (!rows.length && !tb.children.length) host.replaceChildren(el("p", { class: "muted", text: "No requests yet." }));
  for (const r of rows) {
    oldestID = r.id;
    const account = !r.managed && r.account ? r.key_label || r.account : "";
    const key = account ? account : r.managed ? (r.key_label || r.key_id) : keyName(r.key_name || "external");
    const note = r.error || r.price_note || (r.model && !r.priced ? "no price yet" : "");
    tb.append(el("tr", {},
      el("td", { text: when(r.ts) }),
      el("td", { text: r.client || "–" }),
      el("td", {}, account || r.managed ? key : el("span", { class: "badge", text: key })),
      r.model && !refused(r) ? el("td", { class: "muted", text: paidBy(r) }) : el("td"),
      el("td", { text: r.model || r.path }),
      el("td", { class: "num", text: r.model ? compact(r.input_tokens) : "" }),
      el("td", { class: "num", text: r.model ? compact(r.cache_read_tokens) : "" }),
      el("td", { class: "num", text: r.model ? compact(r.cache_write_5m_tokens + r.cache_write_1h_tokens) : "" }),
      el("td", { class: "num", text: r.model ? compact(r.output_tokens) : "" }),
      costCell(r),
      el("td", { class: "num" }, r.status >= 400 ? el("span", { class: "badge err", text: String(r.status) }) : String(r.status)),
      el("td", { class: "num", text: r.duration_ms.toLocaleString() }),
      el("td", { text: r.project || "" }),
      el("td", { class: r.error ? "err-text" : "muted", text: note })));
  }
  document.getElementById("more").hidden = rows.length < 200;
}
document.getElementById("more").addEventListener("click", () => loadRequests(false));

// ---------- keys tab ---------------------------------------------------------------------
// The server keeps the keys in the order they are used and says which one pays now. Every
// key belongs to one budget; a budget covers one or more keys.

let keysData = null;
const budgetForm = document.getElementById("add-budget");
let keysChanges = 0, keysSeq = 0; // a background read never overwrites the answer to a change
const keyTests = {}; // key id -> what the last test said
const TOOLS = [["anthropic", "Claude", "Anthropic keys"], ["openai", "Codex", "OpenAI keys"]];
const NEW_BUDGET = " new"; // not a possible budget id
const nameOf = (k) => k.label || k.id;

const actButton = (act, text, about, cls = "") => el("button", { class: "btn small " + cls, "data-k": act, "data-act": act, "aria-label": `${text}: ${about}`, text });

let editing = null; // {id, form}: the budget whose credit is being edited
function budgetItem(b, d) {
  const names = (b.keys || []).map((id) => d.keys.find((k) => k.id === id)).filter(Boolean).map((k) => nameOf(k) + (k.off ? " (turned off)" : ""));
  const row = b.limit_usd == null
    ? { type: "text", id: "month", label: b.month, value: `${usd(b.spent_usd)} spent, no limit`, resets_at: null }
    : { type: "bar", id: "month", label: b.month, percent: usedUp(b) ? 100 : Math.min(100, b.fraction * 100), value: percent(b.fraction * 100), severity: budgetSeverity(b), resets_at: onHold(b) ? null : b.to, ends: isCredit(b) ? "Expires" : "",
      detail: `${usd(b.spent_usd)} of ${usd(b.limit_usd)}${isCredit(b) && !onHold(b) ? ` · ${usd(b.remaining_usd || 0)} left` : ""}` };
  const open = editing && editing.id === b.id;
  return el("li", { class: "key", "data-k": b.id, "data-id": b.id, tabindex: -1 },
    el("div", { class: "acct-head" }, el("strong", { text: b.name }), isCredit(b) ? el("span", { class: "badge", "data-k": "kind", text: "Monthly credit" }) : null,
      el("span", { class: "row-actions", "data-k": "actions" }, actButton("rename", "Rename", b.name),
        isCredit(b) ? null : actButton("amount", b.limit_usd == null ? "Set amount" : "Change amount", b.name),
        open ? null : actButton("credit", isCredit(b) ? "Edit credit" : "Make it a credit", b.name),
        names.length || d.budgets.length < 2 ? null : actButton("delete", "Delete", b.name, "danger"))),
    onHold(b) ? el("p", { class: "note", "data-k": "why" }, icon("warn"), el("span", { text: `Can't pay now: ${b.why.replace(/\.?$/, ".")}` })) : null,
    meterRow(row, Date.now()),
    isCredit(b) ? el("p", { class: "sub muted", "data-k": "credit", text: creditText(b) }) : null,
    el("p", { class: "sub muted", "data-k": "keys", text: names.length ? `Keys: ${names.join(", ")}` : "No keys in this budget." }),
    open ? editing.form : null);
}

// --- monthly credits that come with a subscription

const CREDIT_COVERS = "Only pays for claude -p and the Agent SDK, not for interactive sessions.";
function creditText(b) {
  const c = b.credit || {};
  return [c.account ? `Comes with ${c.account_name || c.account}.` : "When it expires, enter the next one here.",
    CREDIT_COVERS,
    c.left_at ? `You last entered the amount left on ${dayText(c.left_at)}.` : ""].filter(Boolean).join(" ");
}
function creditAccounts(current, name) {
  const plans = (((statusDoc || planLimits || {}).accounts) || []).filter((a) => a.kind === "plan" && a.tool === "claude");
  return [el("option", { "data-k": " ", value: "", text: "Not listed here", selected: !current }),
    ...(current && !plans.some((a) => a.id === current) ? [{ id: current, name: name || current }] : []).concat(plans).map((a) => el("option", { "data-k": a.id, value: a.id, text: a.name, selected: a.id === current }))];
}
const localTime = (iso) => { const d = new Date(iso); return new Date(d - d.getTimezoneOffset() * 6e4).toISOString().slice(0, 16); }; // for datetime-local
const cents = (v) => (v == null ? "" : v.toFixed(2).replace(/\.00$/, ""));
const LEFT_HELP = "The Claude Console shows how much is left and when it expires. Usage outside the local proxy only counts here once you enter the new amount left. Choose the subscription, so that next month's credit is used too.";
// creditFields are the questions only a credit needs, for a new budget and for an existing one.
function creditFields(b = {}) {
  const c = b.credit || {};
  return [
    el("label", {}, "Left now, in US dollars ", el("input", { name: "left", inputmode: "decimal", size: 12, value: isCredit(b) ? cents(b.remaining_usd) : "", placeholder: "Empty for all of it" })),
    el("label", {}, "Expires ", el("input", { name: "expires", type: "datetime-local", required: true, value: c.expires ? localTime(c.expires) : "" })),
    el("label", {}, "Comes with ", el("select", { name: "account" }, ...creditAccounts(c.account || "", c.account_name))),
    el("p", { class: "hint muted", text: isCredit(b) ? LEFT_HELP : `${CREDIT_COVERS} ${LEFT_HELP}` }),
  ];
}
// readCredit turns the form into what the server wants, or returns [message, field]. b is the
// budget as it was when the form opened: spending goes on while someone types.
function readCredit(f, b = {}) {
  const amount = dollarsFrom(f.amount.value), left = dollarsFrom(f.left.value), when = new Date(f.expires.value);
  if (!(amount > 0)) return ["Enter the granted amount in US dollars, such as 200.", f.amount];
  if (!isAmount(left)) return ["Enter the amount left in US dollars, such as 126.10.", f.left];
  if (Number.isNaN(+when)) return ["Enter the date and time when the credit expires.", f.expires];
  const credit = { expires: b.credit && f.expires.value === f.expires.defaultValue ? b.credit.expires : when.toISOString() };
  // Unchanged, the last entry stays: spending is counted from it. Not if it is about an earlier credit.
  const last = (b.credit || {}).left_at, keep = isCredit(b) && f.left.value === f.left.defaultValue && (!last || Date.parse(last) >= Date.parse(b.from));
  if (!keep && (isCredit(b) || left !== null)) credit.left_usd = left === null ? amount : left;
  return { monthly_usd: amount, credit: { ...credit, account: f.account.value } };
}
function creditForm(b) {
  const form = el("form", { class: "form credit-form", "data-k": "form", "data-keep": "", autocomplete: "off", "aria-label": `Credit of ${b.name}` },
    el("label", {}, "Granted each month, in US dollars ", el("input", { name: "amount", inputmode: "decimal", size: 12, required: true, value: cents(b.limit_usd) })),
    ...creditFields(b),
    el("div", { class: "actions" }, el("button", { class: "btn primary", type: "submit", text: "Save" }), el("button", { class: "btn", type: "button", "data-act": "cancel", text: "Cancel" }),
      isCredit(b) ? el("button", { class: "btn", type: "button", "data-act": "monthly", text: "Make it a monthly budget" }) : null),
    el("p", { class: "result", "aria-live": "polite" }));
  const { amount, left } = form.elements;
  if (isCredit(b) && !(b.credit || {}).left_at) amount.addEventListener("input", () => { // nobody entered what is left, so it follows
    const v = dollarsFrom(amount.value);
    if (v > 0 && left.value === left.defaultValue) left.value = left.defaultValue = cents(Math.max(0, v - b.spent_usd));
  });
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const say = (m) => { const n = form.querySelector(".result"); n.className = "result err-text"; n.textContent = m; };
    const body = readCredit(form.elements, b);
    if (Array.isArray(body)) { say(body[0]); body[1].focus(); return; }
    if (await changeKeys("/api/budgets", "POST", { id: b.id, ...body }, (m) => say(`Not saved: ${m}`))) closeCredit();
  });
  return form;
}
function closeCredit() {
  const id = editing && editing.id;
  editing = null;
  renderKeys();
  const back = [...document.querySelectorAll("#budgets .key")].find((n) => n.dataset.id === id);
  if (back) (back.querySelector("[data-act=credit]") || back).focus({ preventScroll: true });
}

const budgetOptions = (d, current) => [...d.budgets.map((b) => el("option", { "data-k": b.id, value: b.id, text: b.name, selected: b.id === current })),
  el("option", { "data-k": NEW_BUDGET, value: NEW_BUDGET, text: "New budget…" })];

function keyItem(k, i, d) {
  const button = (act, text, cls) => actButton(act, text, nameOf(k), cls);
  const why = k.off ? "Turned off" : k.why_not ? k.why_not[0].toUpperCase() + k.why_not.slice(1) : "";
  const test = keyTests[k.id];
  return el("li", { class: "key" + (k.off ? " off" : ""), "data-k": k.id, "data-id": k.id, tabindex: -1 },
    el("div", { class: "acct-head" },
      el("strong", {}, el("span", { class: "muted", text: `${i + 1}. ` }), nameOf(k)), el("code", { text: k.masked }),
      k.paying ? el("span", { class: "marker", "data-k": "state" }, icon("check"), el("strong", { text: "First for direct API calls" }))
        : el("span", { class: "marker", "data-k": "state" }, why && !k.off ? icon("crit") : null, why || (k.pays_for ? `Pays for ${k.pays_for}` : "Waiting its turn"))),
    el("div", { class: "key-line" },
      el("label", { class: "check" }, el("input", { type: "checkbox", "data-act": "on", "aria-label": `Use ${nameOf(k)}` }), "On"),
      el("label", { class: "check" }, "Budget", el("select", { "data-act": "budget", "aria-label": `Budget for ${nameOf(k)}` }, ...budgetOptions(d, k.budget))),
      el("span", { class: "used" }, `${usd(k.month_cost_usd)} this month`, el("span", { class: "muted", text: ` · ${usd(k.total_cost_usd)} all time · ${k.last_used ? "last used " + when(k.last_used) : "never used"}` }))),
    el("div", { class: "row-actions" },
      i ? button("first", "Move to top") : null, button("rename", "Rename"), button("replace", "Replace key"),
      button("test", "Test"), button("usage", "See usage"), button("delete", "Delete", "danger")),
    test ? el("p", { class: "note " + (test.ok === undefined ? "muted" : test.ok ? "ok-text" : "err-text"), "data-k": "test", role: "status", text: testText(test) }) : null);
}

function renderKeys() {
  const d = keysData;
  document.getElementById("keys-path").textContent = `Saved in ${d.path}. The full keys are never sent to this page.` + (d.load_error ? ` Your last change to that file isn't used because it has a mistake: ${d.load_error}` : "");
  const active = document.activeElement;
  const item = active && active.closest("#tab-keys .key");
  if (editing && !d.budgets.some((b) => b.id === editing.id)) editing = null; // deleted elsewhere
  patch("budgets", d.budgets.length ? [el("ul", { class: "keylist" }, ...d.budgets.map((b) => budgetItem(b, d)))] : [el("p", { class: "muted", text: "No budgets yet. Without one, API keys can spend without a limit." })]);
  patch("key-list", d.keys.length ? TOOLS.map(([provider, tool, what]) => {
    const list = d.keys.filter((k) => k.provider === provider);
    return el("section", { "data-k": provider }, el("h3", {}, tool, el("span", { class: "muted", text: ` · ${what}` })),
      list.length ? el("ol", { class: "keylist" }, ...list.map((k, i) => keyItem(k, i, d))) : el("p", { class: "muted", text: "No keys yet." }));
  }) : [el("p", { class: "muted", text: "No API keys yet. Add one below. Until then, only your subscriptions can pay." })]);
  // what is ticked and chosen are properties, so patching attributes doesn't cover them
  for (const li of document.querySelectorAll("#key-list .key")) {
    const k = d.keys.find((x) => x.id === li.dataset.id);
    li.querySelector("[data-act=on]").checked = !k.off;
    const pick = li.querySelector("[data-act=budget]");
    if (pick.value !== k.budget) pick.value = k.budget;
  }
  const add = document.getElementById("add-key").elements.budget;
  const chosen = add.value;
  patch("add-budget-pick", budgetOptions(d, null));
  add.value = chosen && [...add.options].some((o) => o.value === chosen) ? chosen : add.options[0].value;
  const comes = budgetForm.elements.account, account = comes.value;
  morph(comes, el("select", { name: "account" }, ...creditAccounts("")));
  comes.value = [...comes.options].some((o) => o.value === account) ? account : "";
  syncNewBudget();
  if (item && active !== document.activeElement) {
    const target = active.isConnected ? active : item.isConnected ? item : null;
    if (target) target.focus({ preventScroll: true });
  }

  const inactive = d.inactive || [];
  document.getElementById("inactive-card").hidden = !inactive.length;
  document.getElementById("inactive").replaceChildren(el("table", {},
    el("thead", {}, el("tr", {}, ...["Key", "Kind", "Provider", "Used", "Removed", "Requests", "All time", ""].map((h, i) => el("th", { class: i === 5 || i === 6 ? "num" : "", text: h })))),
    el("tbody", {}, ...inactive.map((k) => el("tr", {},
      el("td", {}, el("strong", { text: keyName(k.name) })),
      el("td", {}, el("span", { class: "badge", text: { external: "Other API key", retired: "Replaced or deleted" }[k.kind] || k.kind })),
      el("td", { text: k.provider }),
      el("td", { class: "muted", text: `${when(k.first_used)} → ${when(k.last_used)}` }),
      el("td", { class: "muted", text: k.retired_at ? when(k.retired_at) : "—" }),
      el("td", { class: "num", text: k.requests.toLocaleString() }),
      el("td", { class: "num", text: usd(k.total_cost_usd) }),
      el("td", {}, el("button", { class: "btn small", text: "See usage", onclick: () => filterKey(k.fp) })))))));
}

// testError says why a key failed. The provider's own answer arrives as JSON; only its message is worth reading.
function testError(t) {
  let why = t.error || "";
  try { why = JSON.parse(why).message || why; } catch { /* plain text */ }
  return (t.status && !why.startsWith(String(t.status)) ? `${t.status} ${why}` : why).trim() || "no answer";
}
const testText = (t) => (t.ok === undefined ? "Testing…" : t.ok ? `Works: ${t.models} models available` : `Doesn't work: ${testError(t)}`);
function showTest(node, t) {
  node.className = "result " + (t.ok ? "ok-text" : "err-text");
  node.textContent = testText(t);
}

function applyKeys(d) { keysData = { ...d, keys: d.keys || [], budgets: d.budgets || [] }; renderKeys(); }
// changeKeys sends one change and shows the answer. onError gets the message; the default is an alert.
async function changeKeys(path, method, body, onError = alert) {
  keysChanges++;
  keysSeq++;
  try { applyKeys(await api(path, { method, ...(body ? { body: JSON.stringify(body) } : {}) })); return true; }
  catch (e) { onError(e.message); if (keysData) renderKeys(); return false; } // puts a refused tick or choice back
  finally { keysChanges--; }
}
async function loadKeys() {
  if (keysChanges) return;
  const seq = ++keysSeq;
  try {
    const d = await api("/api/keys");
    if (seq !== keysSeq) return;
    applyKeys(d);
    if (state.tab === "keys") banner();
    if (!statusDoc && !planLimits) fetchStatus("/api/status").then(renderKeys, () => {}); // for the subscriptions a credit can come with
  } catch (e) { if (state.tab === "keys") banner(`${keysData ? "Not updating" : "Can't show your keys"}: ${unreachable(e)}.`); }
}

// dollarsFrom reads what someone typed: null = left empty (no limit), NaN = not an amount.
function dollarsFrom(text) {
  const t = String(text).trim().replace(/^\$/, "").replace(/,/g, "");
  return t === "" ? null : Number(t);
}
const isAmount = (v) => v === null || v >= 0;
const AMOUNT_HELP = "Enter a dollar amount, such as 200, or leave it empty for no limit.";
// askAmount returns undefined when the person cancels or types something else.
function askAmount(name, current) {
  const typed = prompt(`Monthly amount for ${name} in US dollars, for all its keys together.\nWhen it's used up, its keys aren't used again until next month.\nLeave empty for no limit.`, current == null ? "" : String(current));
  if (typed === null) return undefined;
  const v = dollarsFrom(typed);
  if (isAmount(v)) return v;
  alert(AMOUNT_HELP);
  return undefined;
}
function askName(question, current) { return (prompt(question, current) || "").trim(); }

const keyActions = {
  on: (k, box) => changeKeys("/api/keys", "POST", { id: k.id, off: !box.checked }),
  first: (k) => changeKeys("/api/keys", "POST", { id: k.id, first: true }),
  usage: (k) => filterKey(k.fp),
  budget(k, pick) {
    if (pick.value !== NEW_BUDGET) { changeKeys("/api/keys", "POST", { id: k.id, budget: pick.value }); return; }
    const name = askName(`Name for the new budget of ${nameOf(k)}`, "");
    const amount = name ? askAmount(name, null) : undefined;
    if (amount === undefined) { pick.value = k.budget; return; }
    changeKeys("/api/keys", "POST", { id: k.id, new_budget: { name, monthly_usd: amount } });
  },
  rename(k) {
    const label = askName("New name for this key", nameOf(k));
    if (label) changeKeys("/api/keys", "POST", { id: k.id, label });
  },
  async replace(k) {
    const secret = askName(`New key for ${nameOf(k)} (${k.provider}).\nWhat the old key used stays in your history as its own line.`, "");
    if (secret && (await keyIsFine(k.provider, secret))) changeKeys("/api/keys", "POST", { id: k.id, secret });
  },
  async test(k) {
    keyTests[k.id] = {};
    renderKeys();
    try { keyTests[k.id] = await api(`/api/keys/${encodeURIComponent(k.id)}/test`, { method: "POST" }); }
    catch (e) { keyTests[k.id] = { ok: false, error: e.message }; }
    renderKeys();
  },
  delete(k) {
    if (confirm(`Delete key ${nameOf(k)}? Its history is kept.`)) changeKeys(`/api/keys/${encodeURIComponent(k.id)}`, "DELETE");
  },
};
const budgetActions = {
  rename(b) {
    const name = askName("New name for this budget", b.name);
    if (name) changeKeys("/api/budgets", "POST", { id: b.id, name });
  },
  amount(b) {
    const v = askAmount(b.name, b.limit_usd);
    if (v !== undefined) changeKeys("/api/budgets", "POST", { id: b.id, monthly_usd: v });
  },
  credit(b) {
    editing = { id: b.id, form: creditForm(b) };
    renderKeys();
    editing.form.elements.amount.focus();
  },
  cancel: () => closeCredit(),
  async monthly(b) {
    if (confirm(`Make ${b.name} a monthly budget? Its amount then counts from the 1st of each month, for every session.`) && (await changeKeys("/api/budgets", "POST", { id: b.id, credit: null }))) closeCredit();
  },
  delete(b) {
    if (confirm(`Delete the budget ${b.name}?`)) changeKeys(`/api/budgets/${encodeURIComponent(b.id)}`, "DELETE");
  },
};
// One listener per list: the rows are patched in place, so they carry no handlers.
function wireActions(host, actions, list) {
  for (const type of ["click", "change"]) document.getElementById(host).addEventListener(type, (e) => {
    const control = e.target.closest("[data-act]");
    if (!control || (control.nodeName === "BUTTON") !== (type === "click")) return;
    const x = list().find((y) => y.id === control.closest(".key").dataset.id);
    if (x) actions[control.dataset.act](x, control);
  });
}
wireActions("key-list", keyActions, () => keysData.keys);
wireActions("budgets", budgetActions, () => keysData.budgets);

// keyIsFine tests a new key, and asks before saving one that doesn't work.
async function keyIsFine(provider, secret) {
  let t;
  try { t = await api("/api/keys/test", { method: "POST", body: JSON.stringify({ provider, secret }) }); } catch (e) { t = { ok: false, error: e.message }; }
  return t.ok || confirm(`This key doesn't work: ${testError(t)}. Save it anyway?`);
}

function say(id, text, cls = "") {
  const n = document.getElementById(id);
  n.className = "result " + cls;
  n.textContent = text;
}
document.getElementById("credit-fields").append(...creditFields());
function syncBudgetKind() {
  const credit = budgetForm.elements.kind.value === "credit", part = document.getElementById("credit-fields");
  part.hidden = part.disabled = !credit; // disabled: an empty date there must not stop a monthly budget
  budgetForm.elements.amount.required = credit;
  budgetForm.elements.amount.placeholder = credit ? "e.g. 200" : "Empty for no limit";
  document.getElementById("amount-label").textContent = credit ? "Granted each month, in US dollars" : "US dollars per month";
}
budgetForm.elements.kind.addEventListener("change", syncBudgetKind);
syncBudgetKind();
budgetForm.addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = budgetForm.elements, credit = f.kind.value === "credit";
  let body = credit ? readCredit(f) : { monthly_usd: dollarsFrom(f.amount.value) };
  if (!credit && !isAmount(body.monthly_usd)) body = [AMOUNT_HELP, f.amount];
  if (Array.isArray(body)) { say("budget-result", body[0], "err-text"); body[1].focus(); return; }
  if (await changeKeys("/api/budgets", "POST", { name: f.name.value.trim(), ...body }, (m) => say("budget-result", `Not added: ${m}`, "err-text"))) {
    budgetForm.reset();
    syncBudgetKind();
    say("budget-result", "Added. Choose it for a key below.", "ok-text");
  }
});

const addForm = document.getElementById("add-key");
function syncNewBudget() {
  const isNew = addForm.elements.budget.value === NEW_BUDGET;
  document.getElementById("new-budget").hidden = !isNew;
  addForm.elements.budget_name.required = isNew;
}
addForm.elements.budget.addEventListener("change", syncNewBudget);
document.getElementById("add-test").addEventListener("click", async () => {
  const f = Object.fromEntries(new FormData(addForm));
  say("add-result", "Testing…", "muted");
  try { showTest(document.getElementById("add-result"), await api("/api/keys/test", { method: "POST", body: JSON.stringify({ provider: f.provider, secret: f.secret.trim() }) })); }
  catch (e) { say("add-result", `Doesn't work: ${e.message}`, "err-text"); }
});
addForm.addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = Object.fromEntries(new FormData(addForm));
  const body = { provider: f.provider, label: f.label.trim(), secret: f.secret.trim() };
  if (f.budget === NEW_BUDGET) {
    const amount = dollarsFrom(f.budget_amount);
    if (!isAmount(amount)) { say("add-result", AMOUNT_HELP, "err-text"); addForm.elements.budget_amount.focus(); return; }
    body.new_budget = { name: f.budget_name.trim(), monthly_usd: amount };
  } else body.budget = f.budget;
  say("add-result", "Testing…", "muted");
  if (!(await keyIsFine(body.provider, body.secret))) { say("add-result", "Not saved.", "muted"); return; }
  if (await changeKeys("/api/keys", "POST", body, (m) => say("add-result", `Not saved: ${m}`, "err-text"))) {
    addForm.reset();
    syncNewBudget();
    say("add-result", "Saved.", "ok-text");
  }
});

// ---------- pricing tab ---------------------------------------------------------------

async function pricingAction(kind) {
  try {
    const r = await api(`/api/pricing/${kind}`, { method: "POST", body: "{}" });
    if (r.error) alert(r.error);
  } catch (e) { alert(e.message); }
  loadPricing();
}

async function loadPricing() {
  const host = document.getElementById("price-list");
  let p;
  try { p = await api("/api/pricing"); } catch (e) { banner(`Can't show prices: ${unreachable(e)}.`); return; }
  const s = p.snapshot || {};
  const commitURL = s.commit ? `https://github.com/BerriAI/litellm/blob/${s.commit}/model_prices_and_context_window.json` : null;
  const meta = el("dl", { class: "meta" },
    el("dt", { text: "Source" }), el("dd", { text: s.source || "—" }),
    el("dt", { text: "Release" }), el("dd", { text: s.tag ? `${s.tag} (commit ${s.commit.slice(0, 12)})` : "—" }),
    el("dt", { text: "Checksum (SHA-256)" }), el("dd", {}, el("code", { text: s.upstream_sha256 || "—" })),
    el("dt", { text: "Downloaded" }), el("dd", { text: s.fetched_at || "—" }),
    el("dt", { text: "Models with a price" }), el("dd", { text: String(p.count) }),
    el("dt", { text: "Prices added by hand" }), el("dd", { text: (p.overrides && p.overrides.note) || "internal/pricing/data/overrides.json + data/pricing-overrides.json" }));
  if (commitURL) meta.append(el("dt", { text: "View" }), el("dd", {}, el("a", { href: commitURL, target: "_blank", rel: "noopener", text: "This price list on GitHub" })));
  const rows = (p.models_seen || []).map((m) => el("tr", {},
    el("td", { text: m.model }), el("td", { text: m.provider }), el("td", { text: m.source }),
    ...[m.input, m.cache_read, m.cache_write, m.output].map((v) => el("td", { class: "num", text: "$" + (+v.toFixed(4)) })),
    el("td", { text: m.multipliers ? Object.entries(m.multipliers).map(([k, v]) => `${k}×${v}`).join(" ") : "" })));
  const unpriced = (p.unpriced || []).length
    ? el("p", { class: "err-text", text: "Models without a price: " + p.unpriced.map((u) => `${u.provider}/${u.model} (${u.requests})`).join(", ") })
    : el("p", { class: "ok-text", text: "Every model you've used has a price." });
  const status = el("span", { class: "muted" });
  const a = p.auto || {};
  const st = a.state || {};
  const autoBox = el("div", { class: "auto" },
    el("h2", { text: "Automatic updates" }),
    el("p", { class: "sub muted", text: `Looks for a newer price list every ${a.interval || "24h"}. For safety, a list is used only after it has been public for ${a.min_age || "72h"} and its prices pass a check. If a price changes more than ${a.max_ratio || 2}×, the update waits for your OK. Past requests keep the price they had.` }),
    el("dl", { class: "meta" },
      el("dt", { text: "Status" }), el("dd", { text: a.enabled ? "On" : "Off, by an environment setting" }),
      el("dt", { text: "In use" }), el("dd", { text: `${s.tag || "?"} · ${p.base === "auto-update" ? "updated automatically" : "came with the program"}` }),
      el("dt", { text: "Last check" }), el("dd", {}, ...withCode(st.last_check && !st.last_check.startsWith("0001") ? [when(st.last_check), st.last_result].filter(Boolean).join(": ") : "Not yet")),
      st.last_error ? el("dt", { text: "Error" }) : null, st.last_error ? el("dd", { class: "err-text", text: st.last_error }) : null,
      el("dt", { text: "Next check" }), el("dd", { text: a.next_check ? when(a.next_check) : "—" })),
    st.pending ? el("div", { class: "banner" },
      el("strong", { text: `Price update ${st.pending.tag} is waiting for your OK` }),
      el("ul", {}, ...st.pending.reasons.map((r) => el("li", { text: r }))),
      el("button", { class: "btn primary", text: `Accept ${st.pending.tag}`, onclick: () => pricingAction("accept") })) : null,
    el("div", { class: "actions" },
      el("button", { class: "btn", text: "Check now", onclick: () => pricingAction("check") }),
      p.base === "auto-update" ? el("button", { class: "btn", text: "Use the previous list", onclick: () => confirm("Go back to the previous price list? This update won't be used again by itself.") && pricingAction("rollback") }) : null),
    (st.history || []).length ? el("table", { style: "margin-top:10px" },
      el("thead", {}, el("tr", {}, ...["When", "Change", "How", "Prices changed", "Models +/−"].map((h) => el("th", { text: h })))),
      el("tbody", {}, ...[...st.history].reverse().map((h) => el("tr", {},
        el("td", { text: when(h.at) }), el("td", { text: `${h.from || "?"} → ${h.to}` }), el("td", { text: h.how }),
        el("td", { class: "num", text: String(h.changed || 0) }), el("td", { class: "num", text: `+${h.added || 0} / −${h.removed || 0}` }))))) : null);
  host.replaceChildren(
    el("h2", { text: "Prices" }),
    el("p", { class: "sub muted", text: "Costs are worked out by the local proxy from token counts and a public price list by LiteLLM. Only the list is used, none of LiteLLM's code. Prices for newer models are added by hand." }),
    meta, unpriced,
    p.free_auto_reviews ? el("p", {}, el("code", { text: "codex-auto-review" }),
      " costs $0 with a ChatGPT login. These safety checks do not count toward subscription limits. ",
      el("a", { href: "https://help.openai.com/en/articles/11369540-using-codex-with-your-chatgpt-plan", target: "_blank", rel: "noopener", text: "OpenAI billing details" })) : null,
    autoBox,
    el("div", { class: "actions" },
      el("button", { class: "btn", text: "Add missing prices", onclick: async () => { const r = await api("/api/pricing/reprice", { method: "POST", body: "{}" }); status.textContent = `Requests updated: ${r.updated.toLocaleString()}`; } }),
      el("button", { class: "btn", text: "Recalculate all costs", onclick: async () => { if (!confirm("Recalculate the cost of every past request with today's prices?")) return; const r = await api("/api/pricing/reprice", { method: "POST", body: JSON.stringify({ all: true }) }); status.textContent = `Requests updated: ${r.updated.toLocaleString()}`; } }),
      status),
    el("h2", { style: "margin-top:16px", text: "Prices of models you've used (US dollars per million tokens)" }),
    el("div", { class: "scroll" }, el("table", {},
      el("thead", {}, el("tr", {}, ...["Model", "Provider", "Source", "Input", "Cache read", "Cache write", "Output", "Multipliers"].map((h, i) => el("th", { class: i >= 3 && i <= 6 ? "num" : "", text: h })))),
      el("tbody", {}, ...rows))));
}

// No element may have one of these as its id: the browser would scroll to it.
const TABS = ["accounts", "usage", "requests", "subscriptions", "keys", "pricing"];
const fromHash = location.hash.slice(1);
setTab(TABS.includes(fromHash) ? fromHash : "accounts");
addEventListener("hashchange", () => { const h = location.hash.slice(1); if (TABS.includes(h) && h !== state.tab) setTab(h); });
setInterval(() => { // sooner while older conversations are still being read, because the numbers move
  const reading = overview && overview.history && overview.history.state === "reading";
  if (state.tab === "usage" && !document.hidden && Date.now() - usageAt > (reading ? 9000 : 29000)) loadUsage();
}, 5000);
setInterval(() => { if (state.tab === "keys" && !document.hidden) loadKeys(); }, 15000);
setInterval(() => { if (state.tab === "accounts" && !document.hidden) loadAccounts(); }, 5000);
document.addEventListener("visibilitychange", () => { if (state.tab === "accounts" && !document.hidden) loadAccounts(); });
