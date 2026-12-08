// mqmetry phase F: devices, payload mapping dialog and dashboard widgets.
// Loaded after app.js and shares its globals (state, api, $, text, button…).
"use strict";

const STATUS_ICON = { good: "✓", critical: "✕", unknown: "?" };
const TOPIC_OFFLINE_MS = 5 * 60_000;

// ---------------------------------------------------------------- views and routing

function showView(view) {
  state.view = view;
  const dash = view === "dash";
  $("dash-layout").hidden = !dash;
  $("devices-view").hidden = dash;
  document.querySelectorAll(".dash-view").forEach((el) => (el.hidden = !dash));
  $("nav-dash").classList.toggle("active", dash);
  $("nav-devices").classList.toggle("active", !dash);
  $("device-index").hidden = view !== "devices";
  $("device-page").hidden = view !== "device";
  if (!dash && state.es) { state.es.close(); state.es = null; }
}

function routeFromHash() {
  const h = location.hash;
  const m = h.match(/^#device\/(\d+)$/);
  if (m) return openDevice(+m[1]);
  if (h === "#devices") return openDevices();
  if (state.view !== "dash") {
    showView("dash");
    renderCharts();
  }
}
window.addEventListener("hashchange", routeFromHash);

$("nav-dash").addEventListener("click", () => {
  history.pushState(null, "", location.pathname + location.search);
  routeFromHash();
});
$("nav-devices").addEventListener("click", () => (location.hash = "#devices"));
$("device-back").addEventListener("click", () => (location.hash = "#devices"));
$("payload-hint").addEventListener("click", () => (location.hash = "#devices"));

async function refreshPayloadHint() {
  try {
    const samples = await api("GET", "samples");
    const open = samples.filter((s) => s.structured && !s.mapping).length;
    const hint = $("payload-hint");
    hint.hidden = open === 0;
    hint.textContent = open + (open === 1 ? " topic has" : " topics have") + " records or text that can be configured as a device →";
  } catch { /* hint is optional */ }
}

// ---------------------------------------------------------------- helpers

function statusEl(kind, label) {
  const s = document.createElement("span");
  s.className = "status " + kind;
  const icon = text("span", STATUS_ICON[kind], "icon");
  icon.setAttribute("aria-hidden", "true");
  s.append(icon, text("span", label));
  return s;
}

// fmtShort keeps four significant digits: enough for a tile or a bar.
function fmtShort(v) {
  if (v == null || Number.isNaN(v)) return "–";
  if (Number.isInteger(v) || Math.abs(v) >= 1e4) return Math.round(v).toLocaleString();
  return String(+v.toPrecision(4));
}

function fmtRate(perMin) {
  if (!perMin) return "0";
  return perMin >= 10 ? Math.round(perMin) + "" : perMin.toFixed(1);
}

async function deviceInfo(id, fresh) {
  if (!fresh && state.devInfo.has(id)) return state.devInfo.get(id);
  const d = await api("GET", "devices/" + id);
  state.devInfo.set(id, d);
  return d;
}

function aggLabel(spec) {
  if (spec.agg === "count" || !spec.measure) return "records";
  return spec.agg + " " + spec.measure;
}

function rangeWords() {
  const r = state.range;
  if (r.mode === "zoom") return "selected range";
  const b = document.querySelector('.range [data-span="' + r.span + '"]');
  return "last " + (b ? b.textContent : Math.round(r.span / 3_600_000) + "h");
}

// ---------------------------------------------------------------- widgets (F6)

// makeWidget renders one non-line widget, or a line chart of device data.
// opts: {idx, editable} on dashboards; {adder: true} on the device page.
function makeWidget(spec, container, opts) {
  const card = document.createElement("section");
  card.className = "card" + (spec.type === "table" || (!spec.type && spec.device) ? " wide" : "");
  const head = document.createElement("div");
  head.className = "card-head";
  const title = document.createElement("input");
  title.className = "title";
  title.value = spec.title || "";
  title.setAttribute("aria-label", "Widget title");
  title.readOnly = !opts.editable;
  title.addEventListener("change", () => { spec.title = title.value; markDirty(); });
  head.append(title);
  if (opts.editable) {
    head.append(button("Remove", () => {
      state.dash.charts.splice(opts.idx, 1);
      markDirty();
      renderCharts();
    }, "danger"));
  }
  if (opts.adder && isUser()) {
    head.append(button("+ Dashboard", () => addToDashboard(spec)));
  }
  const body = document.createElement("div");
  body.className = "body";
  const note = text("div", "", "nodata");
  card.append(head, body, note);
  if (opts.editable) card.insertBefore(widgetControls(spec), body);
  container.append(card);

  const rt = { spec, card, body, note, topics: [], seq: 0 };
  const kind = spec.type || "line";
  rt.refresh = async (from, to) => {
    const seq = ++rt.seq;
    try {
      const draw = await WIDGETS[kind](rt, from, to);
      if (seq === rt.seq) draw();
    } catch (e) {
      if (seq !== rt.seq) return;
      body.replaceChildren();
      note.textContent = e.status === 404 ? "Device or topic not found (removed, or not public)." : "Could not load: " + e.message;
    }
  };
  return rt;
}

function query(spec, from, to, extra) {
  const qs = new URLSearchParams({ from, to, agg: spec.agg || "count" });
  if (spec.measure) qs.set("measure", spec.measure);
  for (const [k, v] of Object.entries(extra || {})) if (v) qs.set(k, v);
  return api("GET", "devices/" + spec.device + "/query?" + qs);
}

// singleValue gives the value shown by stat tiles and gauges.
async function singleValue(spec, from, to) {
  if (spec.device) {
    if (spec.agg === "last") {
      const rows = await api("GET", "devices/" + spec.device + "/records?" + new URLSearchParams({ from, to, limit: 50 }));
      const r = rows.find((x) => x.measures && spec.measure in x.measures);
      return { value: r ? r.measures[spec.measure] : null, caption: "last " + spec.measure + (r ? " · " + fmtAge(r.ts) + " ago" : "") };
    }
    const res = await query(spec, from, to);
    const p = res.points[0];
    return { value: p ? p.value : (spec.agg === "count" ? 0 : null), caption: aggLabel(spec) + " · " + rangeWords() + (res.partial ? " (partly unavailable)" : ""), n: p ? p.n : 0 };
  }
  const topic = spec.topics[0];
  const res = await api("GET", "stats?" + new URLSearchParams({ topic, from, to }));
  const st = res.stats[0] || {};
  const agg = spec.agg && spec.agg !== "count" ? spec.agg : "last";
  const v = agg === "last" ? st.last : st[agg];
  return { value: v == null ? null : v, caption: agg + " of " + topic + " · " + rangeWords(), lastTS: st.last_ts };
}

const WIDGETS = {
  async stat(rt, from, to) {
    const v = await singleValue(rt.spec, from, to);
    return () => {
      const wrap = document.createElement("div");
      wrap.className = "stat";
      wrap.append(text("div", fmtShort(v.value), "big"), text("div", v.caption, "sub"));
      rt.body.replaceChildren(wrap);
      rt.note.textContent = v.value == null ? "No data in this range." : "";
    };
  },

  async gauge(rt, from, to) {
    const v = await singleValue(rt.spec, from, to);
    return () => {
      const lo = rt.spec.min ?? 0;
      let hi = rt.spec.max;
      if (hi == null) hi = niceCeil(Math.max(v.value ?? 0, lo + 1) * 1.25);
      const frac = v.value == null ? 0 : Math.min(1, Math.max(0, (v.value - lo) / (hi - lo || 1)));
      rt.body.replaceChildren(gaugeSVG(frac, v.value, lo, hi));
      const cap = text("div", v.caption, "sub muted small");
      cap.style.textAlign = "center";
      rt.body.append(cap);
      rt.note.textContent = v.value == null ? "No data in this range." : "";
    };
  },

  async bar(rt, from, to) {
    const spec = rt.spec;
    const res = await query(spec, from, to, { group: spec.group });
    return () => {
      let pts = res.points.filter((p) => p.value != null);
      pts.sort((a, b) => b.value - a.value);
      const MAX = 12;
      if (pts.length > MAX) {
        const rest = pts.slice(MAX - 1);
        pts = pts.slice(0, MAX - 1);
        pts.push({ group: "Other (" + rest.length + ")", value: foldOther(rest, spec.agg), n: rest.reduce((s, p) => s + p.n, 0) });
      }
      const top = Math.max(0, ...pts.map((p) => p.value));
      const grid = document.createElement("div");
      grid.className = "bars";
      grid.setAttribute("role", "list");
      for (const p of pts) {
        const lbl = text("div", p.group === "" ? "(none)" : p.group, "lbl");
        lbl.title = spec.group + " = " + p.group;
        const track = document.createElement("div");
        track.className = "track";
        const b = document.createElement("div");
        b.className = "bar";
        b.style.width = (top > 0 ? Math.max(0, p.value) / top * 100 : 0) + "%";
        b.title = (p.group || "(none)") + ": " + fmtVal(p.value) + " (" + p.n + " records)";
        track.append(b);
        grid.append(lbl, track, text("div", fmtShort(p.value), "v"));
      }
      rt.body.replaceChildren(grid);
      rt.note.textContent = (pts.length ? aggLabel(spec) + " by " + spec.group + " · " + rangeWords() : "No data in this range.") +
        (res.partial ? " Part of the range is past record retention and was left out." : "");
    };
  },

  async table(rt, from, to) {
    const spec = rt.spec;
    const [dev, rows] = await Promise.all([
      deviceInfo(spec.device),
      api("GET", "devices/" + spec.device + "/records?" + new URLSearchParams({ from, to, limit: 200 })),
    ]);
    return () => {
      const tbl = document.createElement("table");
      tbl.className = "data";
      const hr = document.createElement("tr");
      hr.append(text("th", "time"), ...dev.labels.map((l) => text("th", l)), ...dev.measures.map((m) => text("th", m)));
      tbl.append(hr);
      for (const r of rows) {
        const tr = document.createElement("tr");
        tr.append(text("td", fmtTime(r.ts)),
          ...dev.labels.map((l) => text("td", r.labels[l] ?? "")),
          ...dev.measures.map((m) => text("td", fmtVal(r.measures[m]))));
        tbl.append(tr);
      }
      const wrap = document.createElement("div");
      wrap.className = "tablewrap tall";
      wrap.append(tbl);
      rt.body.replaceChildren(wrap);
      rt.note.textContent = rows.length ? "newest " + rows.length + " records · " + rangeWords() : "No records in this range.";
    };
  },

  async status(rt) {
    const spec = rt.spec;
    let online, last;
    if (spec.device) {
      const d = await deviceInfo(spec.device, true);
      online = d.online;
      last = d.last_seen;
    } else {
      const res = await api("GET", "stats?" + new URLSearchParams({ topic: spec.topics[0], from: "-30d", to: "now" }));
      last = (res.stats[0] || {}).last_ts;
      online = last != null && Date.now() - last <= TOPIC_OFFLINE_MS;
    }
    return () => {
      const wrap = document.createElement("div");
      wrap.className = "stat";
      const st = last == null ? statusEl("unknown", "No data") : online ? statusEl("good", "Online") : statusEl("critical", "Offline");
      st.style.fontSize = "22px";
      wrap.append(st, text("div", last == null ? "never seen" : "last seen " + fmtAge(last) + " ago · " + fmtTime(last), "sub"));
      rt.body.replaceChildren(wrap);
      rt.note.textContent = "";
    };
  },

  // A device measure (or record count) over time, one line per label value.
  async line(rt, from, to) {
    const spec = rt.spec;
    const res = await query(spec, from, to, { group: spec.group, bucket: "auto" });
    return () => {
      const totals = new Map();
      for (const p of res.points) totals.set(p.group, (totals.get(p.group) || 0) + p.n);
      const groups = [...totals.entries()].sort((a, b) => b[1] - a[1]).slice(0, MAX_SERIES).map((e) => e[0]);
      const zero = spec.agg === "count" || spec.agg === "sum";
      const series = groups.map((g) => {
        const pts = res.points.filter((p) => p.group === g);
        return { t: pts.map((p) => p.ts), v: pts.map((p) => p.value) };
      });
      const data = join(series);
      if (zero) data.slice(1).forEach((col) => col.forEach((v, i) => { if (v == null) col[i] = 0; }));
      const labels = groups.map((g) => (spec.group ? (g === "" ? "(none)" : g) : aggLabel(spec)));
      const sig = labels.join("\u0000");
      if (!rt.u || rt.sig !== sig) {
        if (rt.u) { rt.ro.disconnect(); rt.u.destroy(); }
        rt.body.replaceChildren();
        const plot = document.createElement("div");
        plot.className = "plot";
        rt.body.append(plot);
        rt.labels = labels;
        rt.sig = sig;
        rt.u = new uPlot(chartOpts(rt, plot.clientWidth || 500), data, plot);
        rt.ro = new ResizeObserver(() => rt.u.setSize({ width: plot.clientWidth, height: 240 }));
        rt.ro.observe(plot);
      } else {
        rt.u.setData(data);
      }
      rt.note.textContent = (data[0].length ? aggLabel(spec) + (spec.group ? " by " + spec.group : "") + " per bucket" : "No data in this range.") +
        (groups.length < totals.size ? " Showing the " + MAX_SERIES + " largest groups." : "") +
        (res.partial ? " Part of the range is past record retention and was left out." : "");
    };
  },
};

function foldOther(pts, agg) {
  const n = pts.reduce((s, p) => s + p.n, 0);
  switch (agg) {
    case "avg": return pts.reduce((s, p) => s + p.value * p.n, 0) / (n || 1);
    case "min": return Math.min(...pts.map((p) => p.value));
    case "max": return Math.max(...pts.map((p) => p.value));
    default: return pts.reduce((s, p) => s + p.value, 0);
  }
}

function niceCeil(v) {
  if (v <= 0) return 1;
  const e = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * e >= v) return m * e;
  return 10 * e;
}

function gaugeSVG(frac, value, lo, hi) {
  const NS = "http://www.w3.org/2000/svg";
  const el = (tag, attrs) => {
    const e = document.createElementNS(NS, tag);
    for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
    return e;
  };
  const svg = el("svg", { viewBox: "0 0 200 120", role: "img", "aria-label": "gauge " + fmtVal(value) + " of " + fmtVal(hi) });
  const r = 80, cx = 100, cy = 100;
  const pt = (f) => [cx - r * Math.cos(Math.PI * f), cy - r * Math.sin(Math.PI * f)];
  const arc = (f) => {
    const [x, y] = pt(f);
    return "M " + (cx - r) + " " + cy + " A " + r + " " + r + " 0 0 1 " + x.toFixed(2) + " " + y.toFixed(2);
  };
  svg.append(el("path", { d: arc(1), fill: "none", stroke: css("--grid"), "stroke-width": 14, "stroke-linecap": "round" }));
  if (frac > 0) svg.append(el("path", { d: arc(frac), fill: "none", stroke: css("--series-1"), "stroke-width": 14, "stroke-linecap": "round" }));
  const big = el("text", { x: cx, y: cy - 8, "text-anchor": "middle", class: "big" });
  big.textContent = fmtShort(value);
  const l = el("text", { x: cx - r, y: cy + 16, "text-anchor": "middle", class: "lim" });
  l.textContent = fmtVal(lo);
  const h = el("text", { x: cx + r, y: cy + 16, "text-anchor": "middle", class: "lim" });
  h.textContent = fmtVal(hi);
  svg.append(big, l, h);
  const wrap = document.createElement("div");
  wrap.className = "gauge";
  wrap.append(svg);
  return wrap;
}

function addToDashboard(spec) {
  if (!state.dash) state.dash = blankDash();
  const copy = JSON.parse(JSON.stringify(spec));
  delete copy.resolved;
  state.dash.charts.push(copy);
  markDirty();
  $("device-msg").textContent = "Added to " + (state.dash.name ? "“" + state.dash.name + "”" : "the open dashboard") +
    ". Open Dashboards and press Save to keep it.";
}

// ---------------------------------------------------------------- device list (F5)

async function openDevices() {
  showView("devices");
  destroyCharts();
  const tbl = $("device-table");
  tbl.replaceChildren();
  let devices = [];
  try {
    devices = await api("GET", "devices");
  } catch (e) {
    $("device-empty").hidden = false;
    $("device-empty").textContent = "Could not load devices: " + e.message;
    return;
  }
  $("device-empty").hidden = devices.length > 0;
  $("device-empty").textContent = isUser()
    ? "No devices yet. Configure one of the payloads as a device."
    : "No public devices." + (state.me.auth ? " Log in to see more." : "");
  if (devices.length) {
    const hr = document.createElement("tr");
    hr.append(text("th", "Device"), text("th", "Status"), text("th", "Mapping"), text("th", "Last seen"), text("th", "Records/min", "num"));
    tbl.append(hr);
  }
  for (const d of devices) {
    state.devInfo.set(d.id, d);
    const tr = document.createElement("tr");
    tr.className = "click";
    tr.tabIndex = 0;
    const go = () => (location.hash = "#device/" + d.id);
    tr.addEventListener("click", go);
    tr.addEventListener("keydown", (ev) => { if (ev.key === "Enter") go(); });
    const st = document.createElement("td");
    st.append(d.online ? statusEl("good", "Online") : statusEl("critical", "Offline"));
    const name = text("td", d.name);
    if (d.name !== d.key) name.title = d.key;
    tr.append(name, st, text("td", d.mapping_name), text("td", fmtAge(d.last_seen) + " ago"), text("td", fmtRate(d.per_minute), "num"));
    tbl.append(tr);
  }
  if (isUser()) renderPayloads();
}

async function renderPayloads() {
  const tbl = $("payload-table");
  tbl.replaceChildren();
  const [samples, mappings] = await Promise.all([api("GET", "samples"), api("GET", "mappings")]);
  const byID = new Map(mappings.map((m) => [m.id, m]));
  const rows = samples.filter((s) => s.structured || s.mapping);
  if (!rows.length) {
    tbl.append(text("caption", "No messages with records or text seen yet."));
    return;
  }
  const hr = document.createElement("tr");
  hr.append(text("th", "Topic"), text("th", "Last message"), text("th", "Mapping"), text("th", ""));
  tbl.append(hr);
  rows.sort((a, b) => (!!a.mapping - !!b.mapping) || a.topic.localeCompare(b.topic));
  for (const s of rows) {
    const m = byID.get(s.mapping);
    const tr = document.createElement("tr");
    const act = document.createElement("td");
    act.append(button(m ? "Edit mapping" : "Configure as device", () => openMapping(s.topic, m), m ? "" : "primary"));
    tr.append(text("td", s.topic), text("td", fmtAge(s.ts) + " ago"), text("td", m ? m.name : "–"), act);
    tbl.append(tr);
  }
  refreshPayloadHint();
}

// ---------------------------------------------------------------- device page

async function openDevice(id) {
  showView("device");
  let d;
  try {
    d = await deviceInfo(id, true);
  } catch (e) {
    $("device-widgets").replaceChildren(text("p", e.status === 404 ? "No such device (or it is not public)." : e.message, "muted"));
    return;
  }
  state.device = d;
  renderCharts();
}

function deviceSpecs(d) {
  const specs = [
    { title: "Status", type: "status", device: d.id },
    { title: "Records", type: "stat", device: d.id, agg: "count" },
  ];
  for (const m of d.measures.slice(0, 4)) specs.push({ title: "Average " + m, type: "stat", device: d.id, measure: m, agg: "avg" });
  specs.push({ title: "Records over time" + (d.labels[0] ? " by " + d.labels[0] : ""), device: d.id, agg: "count", group: d.labels[0] || "" });
  for (const l of d.labels.slice(0, 4)) specs.push({ title: "Records by " + l, type: "bar", device: d.id, agg: "count", group: l });
  if (d.measures[0] && d.labels[0]) {
    specs.push({ title: "Average " + d.measures[0] + " by " + d.labels[0], type: "bar", device: d.id, measure: d.measures[0], agg: "avg", group: d.labels[0] });
  }
  specs.push({ title: "Latest records", type: "table", device: d.id });
  return specs;
}

function renderDevicePage() {
  const d = state.device;
  if (!d) return;
  const name = $("device-name");
  name.value = d.name;
  name.readOnly = !isUser();
  name.title = "device id: " + d.key;
  $("device-status").replaceChildren(d.online ? statusEl("good", "Online") : statusEl("critical", "Offline"));
  $("device-meta").textContent = "mapping " + d.mapping_name + " · id " + d.key + " · seen since " + fmtTime(d.first_seen) + " · " + fmtRate(d.per_minute) + " records/min";
  $("device-msg").textContent = "";
  const box = $("device-widgets");
  box.replaceChildren();
  for (const spec of deviceSpecs(d)) state.charts.push(makeWidget(spec, box, { adder: true }));
  loadAll();
}

$("device-name").addEventListener("change", async () => {
  const d = state.device;
  try {
    const out = await api("PUT", "devices/" + d.id, { name: $("device-name").value });
    d.name = out.name;
    state.devInfo.set(d.id, d);
    $("device-msg").textContent = "renamed";
  } catch (e) {
    $("device-msg").textContent = "not renamed: " + e.message;
    $("device-name").value = d.name;
  }
});

$("device-mapping").addEventListener("click", async () => {
  const d = state.device;
  const mappings = await api("GET", "mappings");
  const m = mappings.find((x) => x.id === d.mapping);
  if (!m) return;
  // Use a topic the mapping matches that has a sample.
  const samples = await api("GET", "samples");
  const s = samples.find((x) => x.mapping === m.id);
  openMapping(s ? s.topic : m.filter, m);
});

// ---------------------------------------------------------------- mapping dialog (F1, F4, F8)

const ROLE_NAMES = { ignore: "ignore", measure: "measure", label: "label", device: "device id", time: "time" };
const map = { topic: "", mapping: null, sample: null, records: "", roles: new Map(), leaves: [], arrays: [], timer: 0 };

function zoneList() {
  const dl = $("zones");
  if (dl.options.length) return;
  let zones = ["UTC"];
  try { zones = Intl.supportedValuesOf("timeZone"); } catch { /* old browser */ }
  for (const z of zones) dl.append(new Option(z));
}

// walk lists the sample's fields. Arrays of objects are record-list
// candidates; their fields come from the first few elements.
function walk(doc) {
  const leaves = [], arrays = [];
  const visit = (v, path, depth, inArray) => {
    if (Array.isArray(v)) {
      const objs = v.filter((x) => x && typeof x === "object" && !Array.isArray(x)).slice(0, 20);
      if (objs.length && !inArray) {
        const ap = path + "[]";
        arrays.push({ path: ap, depth, count: v.length });
        const merged = {};
        for (const o of objs) for (const [k, x] of Object.entries(o)) if (!(k in merged)) merged[k] = x;
        for (const [k, x] of Object.entries(merged)) visit(x, ap + "." + k, depth + 1, ap);
      } else {
        leaves.push({ path, depth, value: v, kind: "list", inArray, bad: true });
      }
      return;
    }
    if (v && typeof v === "object") {
      if (path) leaves.push({ path, depth, kind: "object", inArray });
      for (const [k, x] of Object.entries(v)) {
        if (k.includes(".") || k.includes("[]") || k === "") {
          leaves.push({ path: (path ? path + "." : "") + k, depth: depth + 1, value: x, kind: "leaf", inArray, bad: true });
          continue;
        }
        visit(x, (path ? path + "." : "") + k, depth + (path ? 1 : 0), inArray);
      }
      return;
    }
    leaves.push({ path, depth, value: v, kind: "leaf", inArray });
  };
  visit(doc, "", 0, "");
  return { leaves, arrays };
}

const isNum = (v) => typeof v === "number" || (typeof v === "string" && v.trim() !== "" && !isNaN(+v));
const lastKey = (p) => p.split(".").pop().replace("[]", "");

function suggest() {
  const { leaves, arrays } = map;
  map.records = arrays.length ? arrays[0].path : "";
  map.roles = new Map();
  let haveTime = false, haveDevice = false;
  for (const l of leaves) {
    if (l.kind !== "leaf" || l.bad) continue;
    if (l.inArray && l.inArray !== map.records) continue;
    const k = lastKey(l.path).toLowerCase();
    const inRec = !!l.inArray;
    let role;
    if (!haveTime && /^(ts|time|timestamp|datetime|date|created_at)$/.test(k)) { role = "time"; haveTime = true; }
    else if (!haveDevice && !inRec && /^(id|device|device_id|deviceid|serial|mac|uid|name)$/.test(k) && !isNum(l.value)) { role = "device"; haveDevice = true; }
    else if (inRec && k === "id") role = "ignore";
    else if (typeof l.value === "boolean") role = "label";
    else if (isNum(l.value)) role = inRec || !map.records ? "measure" : "ignore";
    else if (typeof l.value === "string") role = inRec || !map.records ? "label" : "ignore";
    else role = "ignore";
    map.roles.set(l.path, role);
  }
}

function fromMapping(m) {
  map.records = m.spec.records || "";
  map.roles = new Map();
  if (m.spec.device) map.roles.set(m.spec.device, "device");
  if (m.spec.time) map.roles.set(m.spec.time, "time");
  for (const p of m.spec.labels || []) map.roles.set(p, "label");
  for (const p of m.spec.measures || []) map.roles.set(p, "measure");
}

function specFromRoles() {
  const spec = { records: map.records, device: "", time: "", labels: [], measures: [], zone: $("map-zone").value.trim(), offline_after: +$("map-offline").value || 300 };
  for (const [p, role] of map.roles) {
    const l = map.leaves.find((x) => x.path === p);
    if (l && l.inArray && l.inArray !== map.records) continue; // in a list that is not the records list
    if (role === "device") spec.device = p;
    else if (role === "time") spec.time = p;
    else if (role === "label") spec.labels.push(p);
    else if (role === "measure") spec.measures.push(p);
  }
  return spec;
}

function exampleText(v) {
  if (v === undefined) return "";
  const s = typeof v === "string" ? JSON.stringify(v) : JSON.stringify(v);
  return s && s.length > 60 ? s.slice(0, 57) + "…" : s;
}

function renderTree() {
  const tree = $("map-tree");
  tree.replaceChildren();
  const rows = [];
  if (!map.arrays.length && !map.leaves.length) {
    tree.append(text("p", "This message is not JSON, so it cannot be mapped.", "muted"));
    return;
  }
  if (map.arrays.length) {
    const r = document.createElement("div");
    r.className = "row";
    const none = document.createElement("label");
    none.className = "check";
    const radio = document.createElement("input");
    radio.type = "radio";
    radio.name = "records";
    radio.checked = map.records === "";
    radio.addEventListener("change", () => { map.records = ""; renderTree(); schedulePreview(); });
    none.append(radio, text("span", "No list: each message is one record"));
    r.append(none);
    rows.push(r);
  }
  // Interleave lists and fields in path order.
  const items = [...map.arrays.map((a) => ({ ...a, kind: "array" })), ...map.leaves]
    .sort((a, b) => a.path.replace(/\[\]/g, "").localeCompare(b.path.replace(/\[\]/g, "")) || (a.kind === "array" ? -1 : 1));
  for (const it of items) {
    const r = document.createElement("div");
    r.className = "row";
    r.style.paddingLeft = 4 + it.depth * 16 + "px";
    if (it.kind === "array") {
      r.classList.add("records");
      const lab = document.createElement("label");
      lab.className = "check";
      const radio = document.createElement("input");
      radio.type = "radio";
      radio.name = "records";
      radio.checked = map.records === it.path;
      radio.addEventListener("change", () => { map.records = it.path; renderTree(); schedulePreview(); });
      lab.append(radio, text("span", lastKey(it.path) + "[ ]", "key"));
      r.append(lab, text("span", it.count + " items · records list", "ex"));
      rows.push(r);
      continue;
    }
    const key = text("span", lastKey(it.path), "key");
    if (it.kind === "object") {
      r.append(key, text("span", "{ }", "ex"));
      rows.push(r);
      continue;
    }
    const off = it.bad || (it.inArray && it.inArray !== map.records);
    if (off) r.classList.add("off");
    r.append(key, text("span", exampleText(it.value), "ex"));
    if (it.bad) {
      r.title = it.kind === "list" ? "lists of plain values cannot be mapped" : "field names with dots cannot be mapped";
    } else {
      const sel = document.createElement("select");
      sel.setAttribute("aria-label", "Role of " + it.path);
      for (const [v, n] of Object.entries(ROLE_NAMES)) sel.append(new Option(n, v));
      sel.value = map.roles.get(it.path) || "ignore";
      sel.disabled = off;
      if (off) r.title = "inside a list that is not the records list";
      sel.addEventListener("change", () => {
        const role = sel.value;
        if (role === "device" || role === "time") {
          for (const [p, x] of map.roles) if (x === role) map.roles.set(p, "ignore");
        }
        map.roles.set(it.path, role);
        renderTree();
        schedulePreview();
      });
      r.append(sel);
    }
    rows.push(r);
  }
  tree.append(...rows);
}

function schedulePreview() {
  clearTimeout(map.timer);
  map.timer = setTimeout(preview, 250);
}

async function preview() {
  const note = $("map-note"), tbl = $("map-preview");
  $("map-err").textContent = "";
  const spec = specFromRoles();
  try {
    const out = await api("POST", "mappings/preview", { name: $("map-name").value || "preview", filter: $("map-filter").value.trim(), spec, topic: map.topic });
    const bits = [];
    bits.push(out.records.length + " record" + (out.records.length === 1 ? "" : "s") + " from the last message");
    if (out.devices.length) bits.push("device " + out.devices.join(", "));
    if (!out.matches) bits.push("⚠ the topic filter does not match " + map.topic);
    if (out.taken && (!map.mapping || out.taken !== map.mapping.name)) bits.push("⚠ already mapped by “" + out.taken + "”, which comes first");
    if (out.warning) bits.push("⚠ " + out.warning);
    note.textContent = bits.join(" · ");
    tbl.replaceChildren();
    const labels = spec.labels.map((p) => p.replace(map.records ? map.records + "." : "\u0000", ""));
    const measures = spec.measures.map((p) => p.replace(map.records ? map.records + "." : "\u0000", ""));
    const hr = document.createElement("tr");
    hr.append(text("th", "time"), ...labels.map((l) => text("th", l)), ...measures.map((m) => text("th", m)));
    tbl.append(hr);
    for (const r of out.records.slice(0, 20)) {
      const tr = document.createElement("tr");
      tr.append(text("td", fmtTime(r.ts)), ...labels.map((l) => text("td", r.labels[l] ?? "")), ...measures.map((m) => text("td", fmtVal(r.measures[m]))));
      tbl.append(tr);
    }
  } catch (e) {
    tbl.replaceChildren();
    note.textContent = "";
    $("map-err").textContent = e.message;
  }
}

function canEditMapping(m) {
  return !m || !state.me.auth || state.me.role === "admin" || m.owner === state.me.name;
}

async function openMapping(topic, mapping) {
  zoneList();
  map.topic = topic;
  map.mapping = mapping || null;
  $("map-err").textContent = "";
  $("map-note").textContent = "";
  $("map-preview").replaceChildren();
  $("map-title").textContent = mapping ? "Mapping “" + mapping.name + "”" : "Configure as device";
  let sample;
  try {
    sample = await api("GET", "sample?" + new URLSearchParams({ topic }));
  } catch (e) {
    sample = null;
  }
  map.sample = sample;
  $("map-topic").textContent = sample
    ? "Topic " + topic + " · last message " + fmtAge(sample.ts) + " ago"
    : "No message seen on " + topic + " since mqmetry started keeping samples; the preview needs one.";
  const doc = sample && sample.json !== undefined ? sample.json : null;
  const w = doc && typeof doc === "object" ? walk(doc) : { leaves: [], arrays: [] };
  map.leaves = w.leaves;
  map.arrays = w.arrays;
  if (mapping) fromMapping(mapping); else suggest();
  const editable = canEditMapping(mapping);
  $("map-name").value = mapping ? mapping.name : (topic.split("/").filter(Boolean).slice(0, 1)[0] || topic);
  $("map-filter").value = mapping ? mapping.filter : topic;
  $("map-zone").value = mapping ? mapping.spec.zone : (Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC");
  $("map-offline").value = mapping ? mapping.spec.offline_after : 300;
  $("map-delete").hidden = !mapping || !editable;
  $("map-oldseries").hidden = !mapping || !editable;
  $("map-save").hidden = !editable;
  for (const id of ["map-name", "map-filter", "map-zone", "map-offline"]) $(id).readOnly = !editable;
  if (!editable) $("map-err").textContent = "Only " + (mapping.owner || "its creator") + " or an admin can change this mapping.";
  renderTree();
  if (!editable) $("map-tree").querySelectorAll("select, input").forEach((el) => (el.disabled = true));
  $("map-dlg").showModal();
  if (sample) preview();
}

for (const id of ["map-filter", "map-zone", "map-offline"]) $(id).addEventListener("input", schedulePreview);
$("map-cancel").addEventListener("click", () => $("map-dlg").close());

$("map-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const spec = specFromRoles();
  const body = { name: $("map-name").value.trim(), filter: $("map-filter").value.trim(), spec };
  const msg = "Save this mapping?\n\nFrom now on, messages on " + body.filter + " are stored as device records, for everyone. " +
    "They stop adding to the old flattened series, and past messages are not converted (only the last message is kept).";
  if (!confirm(msg)) return;
  try {
    map.mapping
      ? await api("PUT", "mappings/" + map.mapping.id, body)
      : await api("POST", "mappings", body);
    $("map-dlg").close();
    state.devInfo.clear();
    if (state.view === "device") openDevice(state.device.id); else location.hash = "#devices";
    if (state.view === "devices") openDevices();
    refreshPayloadHint();
  } catch (e) {
    $("map-err").textContent = e.message;
  }
});

$("map-delete").addEventListener("click", async () => {
  const m = map.mapping;
  if (!confirm("Delete mapping “" + m.name + "” with all its devices and their records? Messages on " + m.filter + " go back to being stored as flattened series.")) return;
  try {
    await api("DELETE", "mappings/" + m.id);
    $("map-dlg").close();
    state.devInfo.clear();
    location.hash = "#devices";
    openDevices();
  } catch (e) {
    $("map-err").textContent = e.message;
  }
});

$("map-oldseries").addEventListener("click", async () => {
  const m = map.mapping;
  if (!confirm("Delete the old flattened series under " + m.filter + " (for example " + m.filter.replace(/[+#]/g, "…") + "/data/…)? Their readings and rollups are removed for good.")) return;
  try {
    const out = await api("POST", "mappings/" + m.id + "/delete-old-series");
    $("map-note").textContent = "Deleted " + out.deleted + " old series.";
    refreshTopics();
  } catch (e) {
    $("map-err").textContent = e.message;
  }
});

// ---------------------------------------------------------------- widget settings on dashboards

// widgetControls lets the owner change how a dashboard item is shown (F6).
function widgetControls(spec) {
  const row = document.createElement("div");
  row.className = "wctl";
  const sel = (label, options, value, onChange) => {
    const s = document.createElement("select");
    s.setAttribute("aria-label", label);
    for (const [v, n] of options) s.append(new Option(n, v));
    s.value = value;
    s.addEventListener("change", () => { onChange(s.value); markDirty(); renderCharts(); });
    return s;
  };
  const single = !spec.device && spec.topics && spec.topics.length === 1 && !/[+#]/.test(spec.topics[0]);
  const types = spec.device
    ? [["", "line"], ["stat", "stat tile"], ["gauge", "gauge"], ["bar", "bars by label"], ["table", "records table"], ["status", "status"]]
    : [["", "line"], ["stat", "stat tile"], ["gauge", "gauge"], ["status", "status"]];
  if (!spec.device && !single) return row; // several topics: only a line chart fits
  row.append(text("span", "Show as", "muted small"), sel("Show as", types, spec.type || "", (v) => {
    spec.type = v;
    if (v === "bar" && !spec.group) {
      const d = state.devInfo.get(spec.device);
      spec.group = d && d.labels[0] ? d.labels[0] : "";
    }
    if (!spec.agg) spec.agg = spec.device ? (spec.measure ? "avg" : "count") : "last";
  }));
  const t = spec.type || "";
  if (spec.device && t !== "table" && t !== "status") {
    const d = state.devInfo.get(spec.device);
    const measures = d ? d.measures : (spec.measure ? [spec.measure] : []);
    const labels = d ? d.labels : (spec.group ? [spec.group] : []);
    const aggs = [["count", "count"], ["avg", "average"], ["sum", "sum"], ["min", "min"], ["max", "max"]];
    if (t === "stat" || t === "gauge") aggs.push(["last", "last value"]);
    row.append(sel("Aggregate", aggs, spec.agg || "count", (v) => {
      spec.agg = v;
      if (v !== "count" && !spec.measure) spec.measure = measures[0] || "";
      if (v === "count") spec.measure = "";
    }));
    if (spec.agg && spec.agg !== "count") {
      row.append(text("span", "of", "muted small"), sel("Measure", measures.map((m) => [m, m]), spec.measure || "", (v) => (spec.measure = v)));
    }
    if (t === "bar" || t === "") {
      const opts = t === "bar" ? labels.map((l) => [l, l]) : [["", "no split"], ...labels.map((l) => [l, l])];
      row.append(text("span", "by", "muted small"), sel("Split by label", opts, spec.group || "", (v) => (spec.group = v)));
    }
  } else if (!spec.device && (t === "stat" || t === "gauge")) {
    row.append(sel("Value", [["last", "last value"], ["avg", "average"], ["min", "min"], ["max", "max"], ["sum", "sum"], ["count", "count"]], spec.agg || "last", (v) => (spec.agg = v)));
  }
  if (t === "gauge") {
    for (const k of ["min", "max"]) {
      const inp = document.createElement("input");
      inp.type = "number";
      inp.step = "any";
      inp.placeholder = k === "min" ? "min 0" : "max auto";
      inp.setAttribute("aria-label", "Gauge " + k);
      inp.value = spec[k] ?? "";
      inp.className = "num";
      inp.addEventListener("change", () => {
        spec[k] = inp.value === "" ? undefined : +inp.value;
        markDirty();
        renderCharts();
      });
      row.append(inp);
    }
  }
  return row;
}
