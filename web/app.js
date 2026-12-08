// mqmetry chart page (phase E). Plain JS, no build step; uPlot is embedded.
// Charts are chosen by the user (E2), drag selects a range to zoom (E3).
"use strict";

const MAX_SERIES = 8;        // categorical slots; never cycled
const MAX_ROWS = 50_000;     // ring buffer cap per chart
const $ = (id) => document.getElementById(id);

const state = {
  me: { auth: false, role: "guest" },
  topics: [],                // [{topic, last_ts, last_value}]
  dashboards: [],
  dash: null,                // {id?, name, public, range_ms, charts:[{title, topics, resolved}], owner}
  dirty: false,
  range: { mode: "live", span: 3_600_000 }, // or {mode:"zoom", from, to}
  charts: [],                // runtime per chart
  selected: new Set(),       // topics ticked in the sidebar
  view: "dash",              // dash | devices | device
  device: null,              // device shown on the device page
  devInfo: new Map(),        // device id -> Device, for widgets
  es: null,
};

// ---------------------------------------------------------------- API

async function api(method, path, body) {
  const opt = { method, headers: {}, credentials: "same-origin" };
  if (body !== undefined) {
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  const r = await fetch("api/" + path, opt);
  if (r.status === 204) return null;
  let data = null;
  try { data = await r.json(); } catch { /* empty body */ }
  if (!r.ok) {
    const err = new Error((data && data.error) || r.statusText);
    err.status = r.status;
    throw err;
  }
  return data;
}

// ---------------------------------------------------------------- roles

const isUser = () => state.me.role === "user" || state.me.role === "admin";
function canEdit() {
  const d = state.dash;
  if (!d || !isUser()) return false;
  if (!d.id || state.me.role === "admin" || !state.me.auth) return true;
  return d.owner === state.me.name;
}

function applyRoleVisibility() {
  document.querySelectorAll(".user-only").forEach((el) => (el.hidden = !isUser()));
  document.querySelectorAll(".edit-only").forEach((el) => (el.hidden = !canEdit()));
  const who = $("who");
  who.replaceChildren();
  if (!state.me.auth) return;
  if (state.me.role === "guest") {
    who.append(button("Log in", () => openLogin(), "primary"));
  } else {
    who.append(text("span", state.me.name + " (" + state.me.role + ")", "muted"));
    who.append(button("Password", () => openPassword(false)));
    who.append(button("Log out", async () => { await api("POST", "logout"); location.reload(); }));
  }
}

// ---------------------------------------------------------------- DOM helpers

function text(tag, s, cls) {
  const el = document.createElement(tag);
  el.textContent = s;
  if (cls) el.className = cls;
  return el;
}
function button(label, onClick, cls) {
  const b = text("button", label, cls);
  b.type = "button";
  b.addEventListener("click", onClick);
  return b;
}
const css = (name) => getComputedStyle($("app")).getPropertyValue(name).trim();
const seriesColor = (i) => css("--series-" + (i + 1));

function fmtVal(v) {
  if (v == null || Number.isNaN(v)) return "–";
  const a = Math.abs(v);
  if (a !== 0 && (a >= 1e6 || a < 1e-3)) return v.toExponential(3);
  return String(+v.toPrecision(6));
}
function fmtAge(ms) {
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 90) return s + "s";
  if (s < 5400) return Math.round(s / 60) + "m";
  if (s < 129600) return Math.round(s / 3600) + "h";
  return Math.round(s / 86400) + "d";
}
function fmtTime(ms) {
  const d = new Date(ms);
  return d.toLocaleString(undefined, { year: "numeric", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
}
function commonPrefix(names) {
  if (!names.length) return "";
  let parts = names[0].split("/");
  for (const n of names.slice(1)) {
    const p = n.split("/");
    let i = 0;
    while (i < parts.length && i < p.length && parts[i] === p[i]) i++;
    parts = parts.slice(0, i);
  }
  return parts.join("/");
}
function shortName(topic, prefix) {
  if (prefix && topic.startsWith(prefix + "/")) return topic.slice(prefix.length + 1);
  return topic;
}

// ---------------------------------------------------------------- time range

function windowNow() {
  const r = state.range;
  if (r.mode === "zoom") return [r.from, r.to];
  const now = Date.now();
  return [now - r.span, now];
}

function updateRangeUI() {
  const r = state.range;
  document.querySelectorAll(".range [data-span]").forEach((b) =>
    b.classList.toggle("active", r.mode === "live" && +b.dataset.span === r.span));
  $("back-live").hidden = r.mode === "live";
  $("range-label").textContent = r.mode === "zoom"
    ? fmtTime(r.from) + " – " + fmtTime(r.to) + " (live paused)"
    : "live";
}

function setLive(span) {
  state.range = { mode: "live", span };
  updateRangeUI();
  loadAll();
}

function zoomTo(from, to) {
  if (to - from < 1000) return;
  state.range = { mode: "zoom", from: Math.round(from), to: Math.round(to) };
  updateRangeUI();
  loadAll();
}

// ---------------------------------------------------------------- topics sidebar

function renderTopics() {
  const q = $("topic-search").value.trim().toLowerCase().split(/\s+/).filter(Boolean);
  const list = $("topic-list");
  list.replaceChildren();
  const match = state.topics.filter((t) => q.every((w) => t.topic.toLowerCase().includes(w)));
  const shown = match.slice(0, 500);
  for (const [n, t] of shown.entries()) {
    const li = document.createElement("li");
    const id = "tp-" + n;
    const cb = document.createElement("input");
    cb.type = "checkbox";
    cb.id = id;
    cb.checked = state.selected.has(t.topic);
    cb.hidden = !canEdit();
    cb.addEventListener("change", () => {
      cb.checked ? state.selected.add(t.topic) : state.selected.delete(t.topic);
      updateAddButton();
    });
    const lab = text("label", t.topic);
    lab.htmlFor = id;
    const val = text("span", fmtVal(t.last_value) + " · " + fmtAge(t.last_ts), "val");
    val.title = fmtTime(t.last_ts);
    li.append(cb, lab, val);
    list.append(li);
  }
  $("topic-count").textContent = match.length + " of " + state.topics.length + " topics" +
    (match.length > shown.length ? " (first " + shown.length + " shown; refine the search)" : "");
}

function renderAddTargets() {
  const sel = $("add-target");
  const prev = sel.value;
  sel.replaceChildren();
  sel.append(new Option("to a new chart", "new"));
  (state.dash ? state.dash.charts : []).forEach((c, i) => {
    if (!c.type && !c.device) sel.append(new Option("to: " + (c.title || "chart " + (i + 1)), String(i)));
  });
  if ([...sel.options].some((o) => o.value === prev)) sel.value = prev;
  updateAddButton();
}

function updateAddButton() {
  const n = state.selected.size;
  $("add-btn").disabled = n === 0;
  $("add-btn").textContent = n ? "Add " + n : "Add";
}

function addSelected() {
  const picked = [...state.selected];
  if (!picked.length || !state.dash) return;
  const target = $("add-target").value;
  let chart;
  if (target === "new") {
    const p = commonPrefix(picked);
    chart = { title: p || picked[0], topics: [], resolved: [] };
    state.dash.charts.push(chart);
  } else {
    chart = state.dash.charts[+target];
  }
  const room = MAX_SERIES - chart.resolved.length;
  const fresh = picked.filter((t) => !chart.topics.includes(t));
  if (fresh.length > room) {
    alert("A chart shows at most " + MAX_SERIES + " lines, so colours never repeat. " +
      "Add " + room + " or fewer here, or start a new chart.");
    if (target === "new" && !chart.topics.length) state.dash.charts.pop();
    return;
  }
  chart.topics.push(...fresh);
  chart.resolved.push(...fresh.filter((t) => !chart.resolved.includes(t)));
  state.selected.clear();
  renderTopics();
  markDirty();
  renderCharts();
}

// ---------------------------------------------------------------- dashboards

function blankDash() {
  return { name: "", public: false, range_ms: 3_600_000, charts: [] };
}

function markDirty() {
  state.dirty = true;
  $("dash-state").textContent = "unsaved changes";
}

function renderDashBar() {
  const sel = $("dash-select");
  sel.replaceChildren();
  for (const d of state.dashboards) {
    sel.append(new Option(d.name + (d.public ? " (public)" : "") + (d.owner && isUser() && d.owner !== state.me.name ? " · " + d.owner : ""), String(d.id)));
  }
  if (!state.dash.id && isUser()) sel.append(new Option("(new, unsaved)", "new"));
  sel.value = state.dash.id ? String(state.dash.id) : "new";
  sel.hidden = sel.options.length === 0;
  $("dash-name").value = state.dash.name;
  $("dash-public").checked = !!state.dash.public;
  $("dash-delete").hidden = !canEdit() || !state.dash.id;
  $("dash-state").textContent = state.dirty ? "unsaved changes" : "";
}

async function openDash(id) {
  if (state.dirty && !confirm("Discard unsaved changes to this dashboard?")) {
    renderDashBar();
    return;
  }
  state.dirty = false;
  if (id === "new") {
    state.dash = blankDash();
  } else {
    state.dash = await api("GET", "dashboards/" + id);
  }
  const url = new URL(location.href);
  if (state.dash.id) url.searchParams.set("d", state.dash.id); else url.searchParams.delete("d");
  history.replaceState(null, "", url);
  state.range = { mode: "live", span: state.dash.range_ms || 3_600_000 };
  applyRoleVisibility();
  renderDashBar();
  renderAddTargets();
  renderTopics();
  updateRangeUI();
  renderCharts();
}

async function saveDash() {
  const d = state.dash;
  d.name = $("dash-name").value.trim();
  if (!d.name) {
    $("dash-name").focus();
    $("dash-state").textContent = "give the dashboard a name";
    return;
  }
  d.public = $("dash-public").checked;
  // The dashboard opens with the live range shown when it was saved.
  if (state.range.mode === "live") d.range_ms = state.range.span;
  const body = {
    name: d.name, public: d.public, range_ms: d.range_ms || 3_600_000,
    charts: d.charts.map(({ resolved, ...c }) => c), // resolved is computed by the server
  };
  try {
    const saved = d.id ? await api("PUT", "dashboards/" + d.id, body) : await api("POST", "dashboards", body);
    state.dirty = false;
    state.dash = saved;
    state.dashboards = await api("GET", "dashboards");
    const url = new URL(location.href);
    url.searchParams.set("d", saved.id);
    history.replaceState(null, "", url);
    renderDashBar();
    $("dash-state").textContent = "saved";
  } catch (e) {
    $("dash-state").textContent = "not saved: " + e.message;
  }
}

async function deleteDash() {
  const d = state.dash;
  if (!d.id || !confirm("Delete dashboard “" + d.name + "”?")) return;
  await api("DELETE", "dashboards/" + d.id);
  state.dirty = false;
  state.dashboards = await api("GET", "dashboards");
  await openDash(state.dashboards.length ? state.dashboards[0].id : "new");
}

// ---------------------------------------------------------------- charts

function destroyCharts() {
  for (const c of state.charts) {
    c.ro && c.ro.disconnect();
    c.u && c.u.destroy();
  }
  state.charts = [];
}

// packRows lays dashboard cards out in their saved order with no holes: a
// wide card takes two columns where two fit, and when the next card does not
// fit in what is left of a row, the card before it widens to end the row.
function packRows() {
  const main = $("charts");
  const cols = getComputedStyle(main).gridTemplateColumns.split(" ").filter(Boolean).length || 1;
  let used = 0, prev = null, prevSpan = 0;
  const set = (el, n) => { if (el.style.gridColumn !== "span " + n) el.style.gridColumn = "span " + n; };
  for (const card of main.querySelectorAll(":scope > .card")) {
    const s = Math.min(card.classList.contains("wide") ? 2 : 1, cols);
    if (used + s > cols && prev) { set(prev, prevSpan + cols - used); used = 0; }
    set(card, s);
    prev = card; prevSpan = s;
    used = (used + s) % cols;
  }
  if (used && prev) set(prev, prevSpan + cols - used);
}

function renderCharts() {
  destroyCharts();
  if (state.view !== "dash") {
    if (state.view === "device") renderDevicePage();
    return;
  }
  const main = $("charts");
  main.querySelectorAll(".card").forEach((el) => el.remove());
  const charts = state.dash ? state.dash.charts : [];
  const empty = $("empty");
  empty.hidden = charts.length > 0;
  if (!charts.length) {
    empty.textContent = !isUser()
      ? (state.dashboards.length ? "This dashboard has no charts." : "No public dashboards yet." + (state.me.auth ? " Log in to see more." : ""))
      : "Pick topics on the left and press Add to make a chart.";
  }
  charts.forEach((spec, i) => state.charts.push(
    spec.type || spec.device ? makeWidget(spec, $("charts"), { idx: i, editable: canEdit() }) : makeChart(spec, i)));
  renderAddTargets();
  loadAll();
  connectLive();
}

function makeChart(spec, idx) {
  const card = document.createElement("section");
  card.className = "card";
  const head = document.createElement("div");
  head.className = "card-head";
  const title = document.createElement("input");
  title.className = "title";
  title.value = spec.title;
  title.setAttribute("aria-label", "Chart title");
  title.readOnly = !canEdit();
  title.addEventListener("change", () => { spec.title = title.value; markDirty(); renderAddTargets(); });
  head.append(title);
  const tableBtn = button("Data", () => {
    rt.showTable = !rt.showTable;
    tableBtn.classList.toggle("active", rt.showTable);
    renderTable(rt);
  });
  head.append(tableBtn);
  if (canEdit()) {
    head.append(button("Remove", () => {
      state.dash.charts.splice(idx, 1);
      markDirty();
      renderCharts();
    }, "danger"));
  }
  const prefix = commonPrefix(spec.resolved);
  const chips = document.createElement("div");
  chips.className = "chips";
  spec.resolved.slice(0, MAX_SERIES).forEach((t, i) => {
    const chip = document.createElement("span");
    chip.className = "chip";
    chip.title = t;
    const sw = document.createElement("span");
    sw.className = "sw";
    sw.style.background = seriesColor(i);
    chip.append(sw, text("span", shortName(t, prefix) || t));
    if (canEdit() && spec.topics.includes(t)) {
      const x = button("×", () => {
        spec.topics = spec.topics.filter((n) => n !== t);
        spec.resolved = spec.resolved.filter((n) => n !== t);
        markDirty();
        renderCharts();
      });
      x.setAttribute("aria-label", "Remove " + t);
      chip.append(x);
    }
    chips.append(chip);
  });
  const plot = document.createElement("div");
  plot.className = "plot";
  const note = text("div", "", "nodata");
  const tablewrap = document.createElement("div");
  tablewrap.className = "tablewrap";
  card.append(head, ...(canEdit() ? [widgetControls(spec)] : []), chips, plot, note, tablewrap);
  $("charts").append(card);

  const topics = spec.resolved.slice(0, MAX_SERIES);
  const rt = { spec, topics, prefix, card, plot, note, tablewrap, data: [[], ...topics.map(() => [])], u: null, showTable: false, res: "" };
  rt.u = new uPlot(chartOpts(rt, plot.clientWidth || 500), rt.data, plot);
  rt.ro = new ResizeObserver(() => rt.u.setSize({ width: plot.clientWidth, height: 240 }));
  rt.ro.observe(plot);
  return rt;
}

function chartOpts(rt, width) {
  const axis = { stroke: css("--text-secondary"), grid: { stroke: css("--grid"), width: 1 }, ticks: { stroke: css("--grid"), width: 1 } };
  return {
    width, height: 240, ms: 1,
    scales: { x: { time: true, range: () => windowNow() } },
    axes: [axis, { ...axis, size: 60, values: (u, ticks) => ticks.map(fmtVal) }],
    series: [
      { value: (u, v) => (v == null ? "–" : fmtTime(v)) },
      ...(rt.labels || rt.topics.map((t) => shortName(t, rt.prefix) || t)).map((label, i) => ({
        label,
        stroke: seriesColor(i),
        width: 2,
        spanGaps: true,
        points: { show: false },
        value: (u, v) => fmtVal(v),
      })),
    ],
    legend: { show: (rt.labels || rt.topics).length > 0 },
    cursor: {
      sync: { key: "mqmetry" },
      drag: { x: true, y: false, setScale: false },
      points: { size: 8 },
    },
    hooks: {
      setSelect: [(u) => {
        if (u.select.width > 4) {
          const from = u.posToVal(u.select.left, "x");
          const to = u.posToVal(u.select.left + u.select.width, "x");
          zoomTo(from, to);
        }
        u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
      }],
    },
  };
}

// join turns per-topic series into uPlot's aligned columns.
function join(seriesList) {
  const rows = new Map();
  seriesList.forEach((s, i) => {
    for (let k = 0; k < s.t.length; k++) {
      let row = rows.get(s.t[k]);
      if (!row) { row = new Array(seriesList.length).fill(null); rows.set(s.t[k], row); }
      row[i] = s.v[k];
    }
  });
  const xs = [...rows.keys()].sort((a, b) => a - b);
  const cols = [xs, ...seriesList.map(() => new Array(xs.length))];
  xs.forEach((x, r) => rows.get(x).forEach((v, i) => (cols[i + 1][r] = v)));
  return cols;
}

let loadSeq = 0;
async function loadAll() {
  const seq = ++loadSeq;
  const [from, to] = windowNow();
  await Promise.all(state.charts.map(async (rt) => {
    if (rt.refresh) return rt.refresh(from, to);
    if (!rt.topics.length) {
      rt.note.textContent = "No data for this chart's topics yet.";
      return;
    }
    const qs = new URLSearchParams();
    rt.topics.forEach((t) => qs.append("topic", t));
    qs.set("from", from);
    qs.set("to", to);
    try {
      const h = await api("GET", "history?" + qs);
      if (seq !== loadSeq) return;
      const byTopic = new Map(h.series.map((s) => [s.topic, s]));
      rt.data = join(rt.topics.map((t) => byTopic.get(t) || { t: [], v: [] }));
      rt.res = h.res;
      const n = rt.data[0].length;
      rt.note.textContent = n ? (h.res === "raw" ? "raw readings" : h.res + " averages") : "No data in this range.";
      rt.u.setData(rt.data);
      renderTable(rt);
    } catch (e) {
      rt.note.textContent = "Could not load: " + e.message;
    }
  }));
}

function renderTable(rt) {
  rt.tablewrap.replaceChildren();
  if (!rt.showTable) return;
  const tbl = document.createElement("table");
  tbl.className = "data";
  const hr = document.createElement("tr");
  hr.append(text("th", "time"), ...rt.topics.map((t) => text("th", shortName(t, rt.prefix) || t)));
  tbl.append(hr);
  const xs = rt.data[0];
  for (let r = xs.length - 1; r >= Math.max(0, xs.length - 200); r--) {
    const tr = document.createElement("tr");
    tr.append(text("td", fmtTime(xs[r])), ...rt.topics.map((_, i) => text("td", fmtVal(rt.data[i + 1][r]))));
    tbl.append(tr);
  }
  rt.tablewrap.append(tbl);
  if (xs.length > 200) rt.tablewrap.append(text("div", "newest 200 of " + xs.length + " rows", "muted small"));
}

// ---------------------------------------------------------------- live (ring buffer)

function connectLive() {
  if (state.es) { state.es.close(); state.es = null; }
  const all = new Set();
  state.charts.forEach((rt) => rt.topics.forEach((t) => all.add(t)));
  if (!all.size) return;
  const qs = new URLSearchParams();
  all.forEach((t) => qs.append("topic", t));
  const es = new EventSource("api/live?" + qs);
  let dropped = false;
  es.onerror = () => { dropped = true; };
  es.onopen = () => { if (dropped) { dropped = false; loadAll(); } }; // refill the gap
  es.onmessage = (ev) => {
    if (state.range.mode !== "live") return;
    let rows;
    try { rows = JSON.parse(ev.data); } catch { return; }
    for (const [ts, topic, value] of rows) {
      for (const rt of state.charts) {
        const i = rt.topics.indexOf(topic);
        if (i >= 0) append(rt, ts, i, value);
      }
      const t = state.topics.find((x) => x.topic === topic);
      if (t && ts >= t.last_ts) { t.last_ts = ts; t.last_value = value; }
    }
    scheduleRedraw();
  };
  state.es = es;
}

function append(rt, ts, i, v) {
  const d = rt.data, xs = d[0];
  let r = xs.length;
  if (r && ts <= xs[r - 1]) {            // late or same-time reading: find its row
    let lo = 0, hi = r;
    while (lo < hi) { const m = (lo + hi) >> 1; xs[m] < ts ? (lo = m + 1) : (hi = m); }
    r = lo;
    if (xs[r] === ts) { d[i + 1][r] = v; rt.pending = true; return; }
    for (const col of d) col.splice(r, 0, null);
  } else {
    for (const col of d) col.push(null);
  }
  xs[r] = ts;
  d[i + 1][r] = v;
  rt.pending = true;
}

let redrawQueued = false;
function scheduleRedraw() {
  if (redrawQueued) return;
  redrawQueued = true;
  requestAnimationFrame(() => {
    redrawQueued = false;
    const [from] = windowNow();
    for (const rt of state.charts) {
      if (!rt.pending || !rt.data) continue;
      rt.pending = false;
      const xs = rt.data[0];
      let cut = 0;
      while (cut < xs.length && xs[cut] < from) cut++;
      cut = Math.max(cut, xs.length - MAX_ROWS);
      if (cut > 0) rt.data = rt.data.map((col) => col.slice(cut));
      rt.u.setData(rt.data);
      if (rt.showTable) renderTable(rt);
      if (rt.data[0].length && rt.note.textContent.startsWith("No data")) rt.note.textContent = rt.res === "raw" ? "raw readings" : "";
    }
  });
}

// Keep the live window moving even when no data arrives.
setInterval(() => {
  if (state.range.mode !== "live") return;
  state.charts.forEach((rt) => (rt.pending = true));
  scheduleRedraw();
}, 5000);
// Widgets read aggregates, not the live stream: refresh them now and then.
setInterval(() => {
  if (state.range.mode !== "live" || document.hidden) return;
  const [from, to] = windowNow();
  state.charts.forEach((rt) => rt.refresh && rt.refresh(from, to));
}, 10000);
setInterval(() => { if (isUser() && !document.hidden) refreshTopics(); }, 30000);

async function refreshTopics() {
  try {
    state.topics = await api("GET", "topics");
    renderTopics();
  } catch { /* keep the old list */ }
}

// ---------------------------------------------------------------- login and password

function openLogin() {
  $("login-err").textContent = "";
  $("login-dlg").showModal();
}

$("login-form").addEventListener("submit", async (ev) => {
  if (ev.submitter && ev.submitter.value === "cancel") return;
  ev.preventDefault();
  try {
    await api("POST", "login", { user: $("login-user").value, password: $("login-pass").value });
    location.reload();
  } catch (e) {
    $("login-err").textContent = e.status === 429 ? "Too many failed logins. Wait a minute." : "Wrong user or password.";
  }
});

function openPassword(forced) {
  $("pw-err").textContent = "";
  $("pw-note").textContent = forced ? "This account still has its first password. Choose a new one to continue." : "";
  $("pw-cancel").hidden = forced;
  $("pw-dlg").showModal();
}

$("pw-dlg").addEventListener("cancel", (ev) => { if (state.me.must_change) ev.preventDefault(); });
$("pw-form").addEventListener("submit", async (ev) => {
  if (ev.submitter && ev.submitter.value === "cancel") return;
  ev.preventDefault();
  if ($("pw-new").value !== $("pw-new2").value) {
    $("pw-err").textContent = "The new passwords differ.";
    return;
  }
  try {
    await api("POST", "me/password", { old: $("pw-old").value, new: $("pw-new").value });
    location.reload();
  } catch (e) {
    $("pw-err").textContent = e.message;
  }
});

// ---------------------------------------------------------------- wiring

document.querySelectorAll(".range [data-span]").forEach((b) => b.addEventListener("click", () => setLive(+b.dataset.span)));
$("back-live").addEventListener("click", () => setLive(state.dash ? state.dash.range_ms || 3_600_000 : 3_600_000));
$("range-custom").addEventListener("click", () => {
  const [from, to] = windowNow();
  const local = (ms) => new Date(ms - new Date(ms).getTimezoneOffset() * 60000).toISOString().slice(0, 19);
  $("cr-from").value = local(from);
  $("cr-to").value = local(to);
  $("custom-range").hidden = false;
});
$("cr-cancel").addEventListener("click", () => ($("custom-range").hidden = true));
$("custom-range").addEventListener("submit", (ev) => {
  ev.preventDefault();
  const from = new Date($("cr-from").value).getTime();
  const to = new Date($("cr-to").value).getTime();
  if (!(from < to)) return;
  $("custom-range").hidden = true;
  zoomTo(from, to);
});
$("topic-search").addEventListener("input", renderTopics);
$("add-btn").addEventListener("click", addSelected);
$("dash-select").addEventListener("change", (ev) => openDash(ev.target.value));
$("dash-name").addEventListener("input", () => { state.dash.name = $("dash-name").value; markDirty(); });
$("dash-public").addEventListener("change", () => { state.dash.public = $("dash-public").checked; markDirty(); });
$("dash-save").addEventListener("click", saveDash);
$("dash-new").addEventListener("click", () => openDash("new"));
$("dash-delete").addEventListener("click", deleteDash);
window.addEventListener("beforeunload", (ev) => { if (state.dirty && canEdit()) ev.preventDefault(); });
matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => renderCharts());

async function boot() {
  // Re-pack whenever cards come or go, or the column count may change.
  const main = $("charts");
  new MutationObserver(packRows).observe(main, { childList: true });
  new ResizeObserver(packRows).observe(main);
  try {
    state.me = await api("GET", "me");
  } catch (e) {
    $("empty").hidden = false;
    $("empty").textContent = "Cannot reach mqmetry: " + e.message;
    return;
  }
  applyRoleVisibility();
  if (state.me.must_change) {
    openPassword(true);
    return;
  }
  const [dashboards, topics] = await Promise.all([
    api("GET", "dashboards"),
    isUser() ? api("GET", "topics") : Promise.resolve([]),
  ]);
  state.dashboards = dashboards;
  state.topics = topics;
  const want = new URLSearchParams(location.search).get("d");
  const pick = dashboards.find((d) => String(d.id) === want) || dashboards[0];
  state.view = "dash";
  if (pick) {
    await openDash(pick.id);
  } else {
    await openDash("new");
  }
  if (isUser()) refreshPayloadHint();
  routeFromHash();
}

// devices.js loads after this file and adds the device views.
window.addEventListener("DOMContentLoaded", boot);
