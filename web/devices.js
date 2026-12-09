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
    const open = samples.filter((s) => s.structured && !s.mappings.length).length;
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
  card.className = "card" + (spec.type === "table" || spec.type === "devices" || (!spec.type && spec.device) ? " wide" : "");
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
  // A list of the devices a filter picks (G3), live like the Devices page.
  async devices(rt) {
    const f = rt.spec;
    const qs = new URLSearchParams();
    if (f.status) qs.set("status", f.status);
    if (f.mapping) qs.set("mapping", f.mapping);
    if (f.location) qs.set("location", f.location);
    const ds = await api("GET", "devices" + (qs.size ? "?" + qs : ""));
    return () => {
      const wrap = document.createElement("div");
      wrap.className = "tablewrap";
      const tbl = document.createElement("table");
      tbl.className = "data list";
      deviceTable(tbl, ds, false);
      wrap.append(tbl);
      rt.body.replaceChildren(wrap);
      const off = ds.filter((d) => !d.online).length;
      rt.note.textContent = ds.length
        ? ds.length + " device" + (ds.length === 1 ? "" : "s") + (f.status ? "" : " · " + off + " offline") + (devFilterWords(f) ? " · " + devFilterWords(f, new Map(ds.map((d) => [d.mapping, d.mapping_name]))) : "")
        : "No device matches " + (devFilterWords(f) || "this list") + " right now.";
    };
  },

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
      // Tall on a device page; on a dashboard as tall as a chart, so it
      // does not stretch the cards beside it.
      wrap.className = rt.card.closest("#device-widgets") ? "tablewrap tall" : "tablewrap";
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

// devFilter is the Devices page's query (G2); a "devices" widget stores the
// same three fields.
const devFilter = { status: "", mapping: "", location: "" };
let devList = [];

// devMatch is DeviceFilter.Match on the client: the whole location, any
// case, and "-" for none (G5).
function devMatch(f, d) {
  const loc = (f.location || "").trim();
  return (!f.status || d.online === (f.status === "online")) &&
    (!+f.mapping || d.mapping === +f.mapping) &&
    (!loc || (loc === "-" ? !d.location : (d.location || "").toLowerCase() === loc.toLowerCase()));
}

// sortedSet returns the distinct non-empty values, sorted.
const sortedSet = (xs) => [...new Set(xs.filter(Boolean))].sort((a, b) => a.localeCompare(b));

// fillLocationFilter fills a location filter dropdown: any, none, then the
// locations the devices have. A saved value no device has any more stays
// listed, so the filter still shows what it holds.
function fillLocationFilter(sel, devices, value) {
  const locs = sortedSet(devices.map((d) => d.location));
  if (value && value !== "-" && !locs.some((l) => l.toLowerCase() === value.toLowerCase())) locs.push(value);
  sel.replaceChildren(new Option("Any location", ""), new Option("No location", "-"), ...locs.map((l) => new Option(l)));
  sel.value = locs.find((l) => l.toLowerCase() === (value || "").toLowerCase()) || (value === "-" ? "-" : "");
}

// deviceTable fills tbl with one clickable row per device.
function deviceTable(tbl, devices, withRate) {
  tbl.replaceChildren();
  if (!devices.length) return;
  const hr = document.createElement("tr");
  hr.append(text("th", "Device"), text("th", "Status"), text("th", "Type"), text("th", "Location"), text("th", "Last seen"));
  if (withRate) hr.append(text("th", "Records/min", "num"));
  tbl.append(hr);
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
    const loc = text("td", d.location || "–");
    if (d.location) loc.title = d.location_own ? "set by hand" : "from the device's messages";
    tr.append(name, st, text("td", d.mapping_name), loc, text("td", fmtAge(d.last_seen) + " ago"));
    if (withRate) tr.append(text("td", fmtRate(d.per_minute), "num"));
    tbl.append(tr);
  }
}

function devFilterWords(f, types) {
  const w = [];
  if (f.status) w.push(f.status);
  if (+f.mapping) w.push((types && types.get(+f.mapping)) || "type " + f.mapping);
  if (f.location === "-") w.push("no location");
  else if (f.location) w.push("location “" + f.location + "”");
  return w.join(" · ");
}

function renderDeviceList() {
  const shown = devList.filter((d) => devMatch(devFilter, d));
  deviceTable($("device-table"), shown, true);
  const off = shown.filter((d) => !d.online).length;
  $("devf-count").textContent = devList.length
    ? (shown.length === devList.length ? shown.length + " devices" : shown.length + " of " + devList.length + " devices") + (off ? " · " + off + " offline" : "")
    : "";
  if (devList.length && !shown.length) {
    $("device-empty").hidden = false;
    $("device-empty").textContent = "No device matches these filters.";
  }
}

async function openDevices() {
  showView("devices");
  destroyCharts();
  $("device-table").replaceChildren();
  try {
    devList = await api("GET", "devices");
  } catch (e) {
    $("device-empty").hidden = false;
    $("device-empty").textContent = "Could not load devices: " + e.message;
    return;
  }
  $("device-empty").hidden = devList.length > 0;
  $("device-empty").textContent = isUser()
    ? "No devices yet. Configure one of the payloads as a device."
    : "No public devices." + (state.me.auth ? " Log in to see more." : "");
  $("devf-add").hidden = !isUser();
  const types = new Map(devList.map((d) => [d.mapping, d.mapping_name]));
  const tsel = $("devf-type");
  tsel.replaceChildren(new Option("Any type", ""), ...[...types].sort((a, b) => a[1].localeCompare(b[1])).map(([id, n]) => new Option(n, String(id))));
  tsel.value = types.has(+devFilter.mapping) ? devFilter.mapping : "";
  devFilter.mapping = tsel.value;
  $("devf-status").value = devFilter.status;
  fillLocationFilter($("devf-location"), devList, devFilter.location);
  devFilter.location = $("devf-location").value;
  renderDeviceList();
  if (isUser()) renderPayloads();
}

for (const [id, key, ev] of [["devf-status", "status", "change"], ["devf-type", "mapping", "change"], ["devf-location", "location", "change"]]) {
  $(id).addEventListener(ev, () => {
    devFilter[key] = $(id).value;
    $("device-empty").hidden = devList.length > 0;
    renderDeviceList();
  });
}

$("devf-add").addEventListener("click", () => {
  const types = new Map(devList.map((d) => [d.mapping, d.mapping_name]));
  const spec = { type: "devices", topics: [], title: "Devices" + (devFilterWords(devFilter, types) ? ": " + devFilterWords(devFilter, types) : "") };
  if (devFilter.status) spec.status = devFilter.status;
  if (+devFilter.mapping) spec.mapping = +devFilter.mapping;
  if (devFilter.location.trim()) spec.location = devFilter.location.trim();
  if (!state.dash) state.dash = blankDash();
  state.dash.charts.push(spec);
  markDirty();
  $("devf-count").textContent = "Added to " + (state.dash.name ? "“" + state.dash.name + "”" : "the open dashboard") + ". Open Dashboards and press Save to keep it.";
});

async function renderPayloads() {
  const tbl = $("payload-table");
  tbl.replaceChildren();
  const [samples, mappings] = await Promise.all([api("GET", "samples"), api("GET", "mappings")]);
  const byID = new Map(mappings.map((m) => [m.id, m]));
  const rows = samples.filter((s) => s.structured || s.mappings.length);
  if (!rows.length && !mappings.length) {
    tbl.append(text("caption", "No messages with records or text seen yet."));
    return;
  }
  const hr = document.createElement("tr");
  hr.append(text("th", "Topics"), text("th", "Last message"), text("th", "Device types"), text("th", ""));
  tbl.append(hr);
  // One row per pattern, not per topic (H4): topics a device type takes are
  // grouped by the filters of their types; the rest by the filter the dialog
  // would propose (the id level as +), or alone when no level looks like an id.
  const groups = new Map();
  for (const s of rows) {
    const types = s.mappings.map((id) => byID.get(id)).filter(Boolean);
    let key;
    if (types.length) key = "t:" + [...new Set(types.map((m) => m.filter))].sort().join(" · ");
    else { const lv = guessLevel(s.topic); key = "u:" + (lv ? levelFilter(s.topic, lv) : s.topic); }
    if (!groups.has(key)) groups.set(key, { pattern: key.slice(2), types: new Map(), topics: [] });
    const g = groups.get(key);
    g.topics.push(s);
    for (const m of types) g.types.set(m.id, m);
  }
  const list = [...groups.values()].sort((a, b) => (!!a.types.size - !!b.types.size) || a.pattern.localeCompare(b.pattern));
  for (const g of list) {
    g.topics.sort((a, b) => b.ts - a.ts);
    const newest = g.topics[0];
    const tr = document.createElement("tr");
    const pat = document.createElement("td");
    // A row names its pattern, even with one topic so far; a topic shows
    // as itself only when it is its own pattern.
    if (g.pattern === newest.topic && g.topics.length === 1) {
      pat.textContent = newest.topic + (newest.shapes > 1 ? " (" + newest.shapes + " kinds of message)" : "");
    } else {
      const det = document.createElement("details");
      const sum = document.createElement("summary");
      sum.append(text("span", g.pattern, "key"), text("span", " · " + g.topics.length + (g.topics.length === 1 ? " topic" : " topics"), "muted small"));
      const ul = document.createElement("ul");
      ul.className = "topic-list small";
      for (const t of g.topics) ul.append(text("li", t.topic + " · " + fmtAge(t.ts) + " ago"));
      det.append(sum, ul);
      pat.append(det);
    }
    const kinds = document.createElement("td");
    if (!g.types.size) kinds.textContent = "–";
    for (const m of g.types.values()) {
      const t = g.topics.find((x) => x.mappings.includes(m.id)) || newest;
      const b = button(m.name, () => openMapping(t.topic, m));
      b.title = "Edit device type " + m.name + " (" + m.filter + ")" + (m.spec.when.length ? " when " + m.spec.when.map(condText).join(", ") : "");
      // Listed here but taking none of these messages: another type gets them first (H5).
      if (!g.topics.some((x) => x.takers.includes(m.id))) {
        b.classList.add("unused");
        b.textContent = m.name + " · takes nothing";
        b.title += ". It takes none of these messages: another device type gets them first. Delete it, or give it conditions.";
      }
      kinds.append(b, " ");
    }
    const act = document.createElement("td");
    act.append(button(g.types.size ? "+ Device type" : "Configure as device", () => openMapping(newest.topic, null), g.types.size ? "" : "primary"));
    tr.append(pat, text("td", fmtAge(newest.ts) + " ago"), kinds, act);
    tbl.append(tr);
  }
  // Device types whose filter matches no topic seen: listed so they can be
  // fixed or deleted, as nothing else leads to them (H5).
  const used = new Set(samples.flatMap((s) => s.mappings));
  for (const m of mappings.filter((x) => !used.has(x.id))) {
    const tr = document.createElement("tr");
    const pat = document.createElement("td");
    pat.append(text("span", m.filter, "key"), text("span", " · no topic seen matches", "muted small"));
    const kinds = document.createElement("td");
    const b = button(m.name + " · takes nothing", () => openMapping(m.filter, m));
    b.classList.add("unused");
    b.title = "No topic seen matches " + m.filter + " (+ is exactly one level, # any number). Edit its filter, or delete it.";
    kinds.append(b);
    tr.append(pat, text("td", "–"), kinds, document.createElement("td"));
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
  // The location dropdown lists every device's message location.
  if (isUser() && !devList.length) devList = await api("GET", "devices").catch(() => []);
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
  $("device-offline").value = d.offline_after;
  $("device-offline").readOnly = !isUser();
  $("device-offline-reset").hidden = !d.offline_after_own || !isUser();
  $("device-offline").title = d.offline_after_own ? "set on this device" : "the device type's default";
  fillDeviceLocation(d);
  $("device-meta").textContent = "type " + d.mapping_name + " · id " + d.key + " · seen since " + fmtTime(d.first_seen) + " · " + fmtRate(d.per_minute) + " records/min";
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
  const s = samples.find((x) => x.mappings.includes(m.id));
  openMapping(s ? s.topic : m.filter, m);
});

// ---------------------------------------------------------------- mapping dialog (F1, F4, F8)

const ROLE_NAMES = { ignore: "ignore", measure: "measure", label: "label", device: "device id", time: "time", location: "location" };
const SINGLE_ROLES = ["device", "time", "location"]; // at most one field each
const map = { topic: "", mapping: null, sample: null, example: 0, when: [], records: "", roles: new Map(), leaves: [], arrays: [], timer: 0,
  level: 0, filterAuto: true, seen: [] };

// levelFilter is topic with its level n (from 1) made a wildcard (H2).
function levelFilter(topic, n) {
  return topic.split("/").map((l, i) => (i === n - 1 ? "+" : l)).join("/");
}

// guessLevel picks the topic level that looks like a device id: the one
// with the longest run of hex characters, at least 6 and with a digit (H1).
function guessLevel(topic) {
  let best = 0, bestLen = 5;
  topic.split("/").forEach((l, i) => {
    for (const run of l.match(/[0-9A-Fa-f:]{6,}/g) || []) {
      if (/\d/.test(run) && run.length > bestLen) { best = i + 1; bestLen = run.length; }
    }
  });
  return best;
}

function renderLevel() {
  const sel = $("map-level");
  const lv = map.topic.split("/");
  sel.replaceChildren(new Option("no: a field, or the whole topic", "0"),
    ...lv.map((l, i) => new Option("level " + (i + 1) + ": " + (l || "(empty)"), String(i + 1))));
  if (map.level > lv.length) sel.append(new Option("level " + map.level, String(map.level)));
  sel.value = String(map.level);
}

function renderCover() {
  const f = $("map-filter").value.trim();
  const hits = map.seen.filter((t) => topicMatchesFilter(f, t));
  $("map-cover").textContent = !f ? "" : hits.length === 1 ? "covers 1 topic seen" :
    "covers " + hits.length + " topics seen" + (hits.length ? ": " + hits.slice(0, 3).join(", ") + (hits.length > 3 ? ", …" : "") : "");
}

function exampleDoc(ex) {
  return ex && ex.json !== undefined && typeof ex.json === "object" && ex.json !== null ? ex.json : null;
}

// useExample shows the fields of another kept message. The mapping stays
// as it is: the records list and roles were set on the first example.
function useExample(i) {
  map.example = i;
  const doc = map.sample ? exampleDoc(map.sample.examples[i]) : null;
  const w = doc ? walk(doc) : { leaves: [], arrays: [] };
  map.leaves = w.leaves;
  map.arrays = w.arrays;
  renderTree();
  renderWhen();
  schedulePreview();
}

$("map-example").addEventListener("change", () => useExample(+$("map-example").value));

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
  let haveTime = false, haveDevice = false, haveLoc = false;
  for (const l of leaves) {
    if (l.kind !== "leaf" || l.bad) continue;
    if (l.inArray && l.inArray !== map.records) continue;
    const k = lastKey(l.path).toLowerCase();
    const inRec = !!l.inArray;
    let role;
    if (!haveTime && /^(ts|time|timestamp|datetime|date|created_at)$/.test(k)) { role = "time"; haveTime = true; }
    else if (!haveDevice && !inRec && /^(id|device|device_id|deviceid|serial|mac|uid|name)$/.test(k) && !isNum(l.value)) { role = "device"; haveDevice = true; }
    else if (!haveLoc && /^(location|site|room|zone|area|place|building|floor)$/.test(k) && typeof l.value === "string") { role = "location"; haveLoc = true; }
    else if (inRec && k === "id") role = "ignore";
    else if (typeof l.value === "boolean") role = "label";
    else if (isNum(l.value)) role = inRec || !map.records ? "measure" : "ignore";
    else if (typeof l.value === "string") role = inRec || !map.records ? "label" : "ignore";
    else role = "ignore";
    map.roles.set(l.path, role);
  }
  map.level = haveDevice ? 0 : guessLevel(map.topic);
}

function fromMapping(m) {
  map.when = (m.spec.when || []).map((c) => ({ ...c }));
  map.records = m.spec.records || "";
  map.level = m.spec.device_level || 0;
  map.roles = new Map();
  if (m.spec.device) map.roles.set(m.spec.device, "device");
  if (m.spec.time) map.roles.set(m.spec.time, "time");
  if (m.spec.location) map.roles.set(m.spec.location, "location");
  for (const p of m.spec.labels || []) map.roles.set(p, "label");
  for (const p of m.spec.measures || []) map.roles.set(p, "measure");
}

function specFromRoles() {
  const spec = { records: map.records, device: "", device_level: map.level, time: "", location: "", labels: [], measures: [], zone: $("map-zone").value.trim(), offline_after: +$("map-offline").value || 300,
    when: map.when.filter((c) => c.path) };
  for (const [p, role] of map.roles) {
    const l = map.leaves.find((x) => x.path === p);
    if (l && l.inArray && l.inArray !== map.records) continue; // in a list that is not the records list
    if (role === "device") { if (!map.level) spec.device = p; }
    else if (role === "time") spec.time = p;
    else if (role === "location") spec.location = p;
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
  if (map.records && !map.arrays.some((x) => x.path === map.records)) {
    tree.append(text("p", "This message has no " + map.records + " list, so it holds no records; switch examples to edit the records list.", "muted small"));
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
        if (SINGLE_ROLES.includes(role)) {
          for (const [p, x] of map.roles) if (x === role) map.roles.set(p, "ignore");
        }
        if (role === "device" && map.level) { map.level = 0; renderLevel(); } // a field names the device now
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
    const out = await api("POST", "mappings/preview", { id: map.mapping ? map.mapping.id : 0, name: $("map-name").value || "preview", filter: $("map-filter").value.trim(), spec, topic: map.topic, example: map.example });
    map.lastPreview = out;
    const bits = [];
    bits.push(out.records.length + " record" + (out.records.length === 1 ? "" : "s") + " from this message");
    if (!out.records.length && out.devices.length) bits.push("messages like this only mark the device as seen");
    if (out.devices.length) bits.push("device " + out.devices.join(", "));
    if (!out.matches) bits.push("⚠ the topic filter does not match " + map.topic);
    if (out.matches && !out.accepts) bits.push("this message does not meet the conditions, so it is not this device type");
    else if (out.taken) bits.push("⚠ device type “" + out.taken + "” takes this message first; add conditions to tell them apart");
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
  $("map-title").textContent = mapping ? "Device type “" + mapping.name + "”" : "New device type";
  let sample;
  try {
    sample = await api("GET", "sample?" + new URLSearchParams({ topic }));
  } catch (e) {
    sample = null;
  }
  map.sample = sample;
  const exs = sample ? sample.examples : [];
  $("map-topic").textContent = exs.length
    ? "Topic " + topic + " · last message " + fmtAge(exs[0].ts) + " ago"
    : "No message seen on " + topic + " since mqmetry started keeping samples; the preview needs one.";
  // One option per kind of message; start on one that has a records list.
  const sel = $("map-example");
  sel.replaceChildren();
  // Device types on this topic, in the order a message tries them.
  const types = exs.length ? (await api("GET", "mappings"))
    .filter((m) => topicMatchesFilter(m.filter, topic))
    .sort((a, b) => (!b.spec.when.length - !a.spec.when.length) || a.id - b.id) : [];
  const takenBy = (doc) => (doc ? types.find((m) => acceptsDoc(m.spec, doc)) : null);
  let pick = -1;
  exs.forEach((ex, i) => {
    const doc = exampleDoc(ex);
    const w = doc ? walk(doc) : { leaves: [], arrays: [] };
    const fields = w.leaves.filter((l) => l.kind === "leaf").length;
    const what = !doc ? "not JSON" : w.arrays.length ? "list " + w.arrays[0].path + ", " + fields + " fields" : "no list, " + fields + " fields";
    const t = takenBy(doc);
    sel.append(new Option(fmtAge(ex.ts) + " ago · " + what + (types.length ? " → " + (t ? t.name : "no device type yet") : ""), String(i)));
    if (pick < 0 && w.arrays.length) pick = i; // newest message that has a records list
  });
  if (pick < 0) pick = 0;
  // A new type on a topic that has types already: start on a message none
  // of them takes yet (one with a records list if possible).
  if (!mapping && exs.length > 1) {
    const free = exs.map((ex, i) => i).filter((i) => {
      const doc = exampleDoc(exs[i]);
      return doc && !takenBy(doc);
    });
    if (free.length) pick = free.find((i) => walk(exampleDoc(exs[i])).arrays.length) ?? free[0];
  }
  sel.value = String(pick);
  $("map-example-wrap").hidden = exs.length < 2;
  map.example = pick;
  const doc = exs.length ? exampleDoc(exs[pick]) : null;
  const w = doc ? walk(doc) : { leaves: [], arrays: [] };
  map.leaves = w.leaves;
  map.arrays = w.arrays;
  if (mapping) fromMapping(mapping); else { map.when = []; suggest(); }
  renderWhen();
  const editable = canEditMapping(mapping);
  $("map-name").value = mapping ? mapping.name : (topic.split("/").filter(Boolean).slice(0, 1)[0] || topic);
  map.filterAuto = !mapping;
  map.lastPreview = null;
  $("map-filter").value = mapping ? mapping.filter : map.level ? levelFilter(topic, map.level) : topic;
  try { map.seen = (await api("GET", "samples")).map((x) => x.topic); } catch { map.seen = []; }
  renderLevel();
  renderCover();
  $("map-zone").value = mapping ? mapping.spec.zone : (Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC");
  $("map-offline").value = mapping ? mapping.spec.offline_after : 300;
  $("map-delete").hidden = !mapping || !editable;
  $("map-oldseries").hidden = !mapping || !editable;
  $("map-save").hidden = !editable;
  for (const id of ["map-name", "map-filter", "map-zone", "map-offline"]) $(id).readOnly = !editable;
  $("map-level").disabled = !editable;
  if (!editable) $("map-err").textContent = "Only " + (mapping.owner || "its creator") + " or an admin can change this device type.";
  renderTree();
  if (!editable) $("map-tree").querySelectorAll("select, input").forEach((el) => (el.disabled = true));
  $("map-dlg").showModal();
  if (exs.length) preview();
}

for (const id of ["map-filter", "map-zone", "map-offline"]) $(id).addEventListener("input", schedulePreview);
$("map-filter").addEventListener("input", () => { map.filterAuto = false; renderCover(); });
$("map-level").addEventListener("change", () => {
  map.level = +$("map-level").value;
  if (map.level) {
    for (const [p, x] of map.roles) if (x === "device") map.roles.set(p, "ignore"); // the topic names the device now
    if (map.filterAuto) $("map-filter").value = levelFilter(map.topic, map.level);
  } else if (map.filterAuto) {
    $("map-filter").value = map.topic;
  }
  renderCover();
  renderTree();
  schedulePreview();
});
$("map-cancel").addEventListener("click", () => $("map-dlg").close());

$("map-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const spec = specFromRoles();
  const body = { name: $("map-name").value.trim(), filter: $("map-filter").value.trim(), spec };
  // The server checks the filter against the topic this type is made from (H5).
  if (!/[+#]/.test(map.topic)) body.topic = map.topic;
  const pv = map.lastPreview;
  if (body.topic && !topicMatchesFilter(body.filter, body.topic)) {
    $("map-err").textContent = "Not saved: the topic filter " + body.filter + " does not match " + body.topic +
      ", the topic this device type is made from, so it would get none of its messages. + stands for exactly one level, # for any number.";
    return;
  }
  if (pv && pv.accepts && pv.taken) {
    $("map-err").textContent = "Not saved: device type “" + pv.taken + "” takes this message first, so this one would get none of it. " +
      "Add a condition here that tells them apart, or edit that type instead.";
    return;
  }
  const msg = "Save this device type?\n\nFrom now on, messages on " + body.filter + (spec.when.length ? " where " + spec.when.map(condText).join(" and ") : "") +
    " are stored as device records, for everyone. " +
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
  if (!confirm("Delete device type “" + m.name + "” with all its devices and their records? Messages on " + m.filter + " go back to being stored as flattened series.")) return;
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
  if (spec.type === "devices") {
    // Filters of a device list (G3): status, device type, location.
    const done = () => { markDirty(); renderCharts(); };
    const st = document.createElement("select");
    st.setAttribute("aria-label", "Status");
    for (const [v, n] of [["", "any status"], ["online", "online"], ["offline", "offline"]]) st.append(new Option(n, v));
    st.value = spec.status || "";
    st.addEventListener("change", () => { if (st.value) spec.status = st.value; else delete spec.status; done(); });
    const ty = document.createElement("select");
    ty.setAttribute("aria-label", "Device type");
    ty.append(new Option("any type", ""));
    if (spec.mapping) ty.append(new Option("type " + spec.mapping, String(spec.mapping)));
    ty.value = spec.mapping ? String(spec.mapping) : "";
    api("GET", "mappings").then((ms) => {
      ty.replaceChildren(new Option("any type", ""), ...ms.map((m) => new Option(m.name, String(m.id))));
      ty.value = spec.mapping ? String(spec.mapping) : "";
    }).catch(() => {});
    ty.addEventListener("change", () => { if (+ty.value) spec.mapping = +ty.value; else delete spec.mapping; done(); });
    const loc = document.createElement("select");
    loc.setAttribute("aria-label", "Location");
    fillLocationFilter(loc, [], spec.location || "");
    api("GET", "devices").then((ds) => fillLocationFilter(loc, ds, spec.location || "")).catch(() => {});
    loc.addEventListener("change", () => { if (loc.value) spec.location = loc.value; else delete spec.location; done(); });
    row.append(text("span", "Show", "muted small"), st, ty, loc);
    return row;
  }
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

// ---------------------------------------------------------------- device type conditions (F10)

function condText(c) {
  return c.path + (!c.equals.length ? " is present" : c.equals.length === 1 ? " = " + c.equals[0] : " is one of " + c.equals.join(", "));
}

const scalarText = (v) => (v != null && typeof v !== "object" ? String(v) : "");
const splitValues = (s) => s.split(",").map((x) => x.trim()).filter(Boolean);

// acceptsDoc is MapSpec.accepts on the client: do a type's conditions hold?
function acceptsDoc(spec, doc) {
  return (spec.when || []).every((c) => {
    let v = doc;
    for (const k of c.path.split(".")) v = v && typeof v === "object" && !Array.isArray(v) ? v[k] : undefined;
    return v != null && (!c.equals.length || c.equals.includes(scalarText(v)));
  });
}

// Fields a condition can test: outside any list, from the example shown.
function condFields() {
  return map.leaves.filter((l) => l.kind === "leaf" && !l.inArray && !l.bad);
}

function renderWhen() {
  const box = $("map-when");
  box.replaceChildren();
  const editable = canEditMapping(map.mapping);
  map.when.forEach((c, i) => {
    const row = document.createElement("div");
    row.className = "wctl";
    const sel = document.createElement("select");
    sel.setAttribute("aria-label", "Condition field");
    const paths = condFields().map((l) => l.path);
    if (c.path && !paths.includes(c.path)) paths.unshift(c.path); // not in this example
    for (const p of paths) sel.append(new Option(p, p));
    sel.value = c.path;
    sel.disabled = !editable;
    const val = document.createElement("input");
    val.value = c.equals.join(", ");
    val.placeholder = "any value (present); several: a, b";
    val.setAttribute("aria-label", "Condition value");
    val.readOnly = !editable;
    sel.addEventListener("change", () => {
      c.path = sel.value;
      const l = map.leaves.find((x) => x.path === c.path);
      c.equals = l && scalarText(l.value) ? [scalarText(l.value)] : [];
      renderWhen();
      schedulePreview();
    });
    val.addEventListener("input", () => { c.equals = splitValues(val.value); schedulePreview(); });
    row.append(sel, text("span", "=", "muted small"), val);
    if (editable) row.append(button("×", () => { map.when.splice(i, 1); renderWhen(); schedulePreview(); }));
    box.append(row);
  });
  $("map-when-add").hidden = !editable;
}

$("map-when-add").addEventListener("click", () => {
  const fields = condFields();
  // Start with a field that names a kind of message, if there is one.
  const l = fields.find((x) => /^(type|kind|action|model|event|msg_?type|device_?type)$/i.test(lastKey(x.path))) || fields[0];
  if (!l) return;
  map.when.push({ path: l.path, equals: scalarText(l.value) ? [scalarText(l.value)] : [] });
  renderWhen();
  schedulePreview();
});

// ---------------------------------------------------------------- per-device offline time (F5)

async function saveOffline(value) {
  const d = state.device;
  try {
    const out = await api("PUT", "devices/" + d.id, { offline_after: value });
    Object.assign(d, out);
    state.devInfo.set(d.id, d);
    renderDevicePage();
    $("device-msg").textContent = value === null ? "offline time back to the type default" : "offline time saved";
  } catch (e) {
    $("device-msg").textContent = "not saved: " + e.message;
    $("device-offline").value = d.offline_after;
  }
}

$("device-offline").addEventListener("change", () => {
  const v = Math.round(+$("device-offline").value);
  if (v > 0) saveOffline(v);
});
$("device-offline-reset").addEventListener("click", () => saveOffline(null));

// fillDeviceLocation offers the device's own messages' location, then every
// location devices' messages report (G5): picking one sets it by hand.
function fillDeviceLocation(d) {
  const sel = $("device-location");
  const locs = sortedSet(devList.map((x) => x.location_payload).concat(d.location_payload, d.location_own ? d.location : ""));
  const own = d.location_payload ? "From its messages: " + d.location_payload : "From its messages (none)";
  sel.replaceChildren(new Option(own, ""), ...locs.map((l) => new Option(l)));
  sel.value = d.location_own ? d.location : "";
  sel.disabled = !isUser();
  sel.title = d.location_own ? "set by hand" + (d.location_payload ? "; its messages say " + d.location_payload : "")
    : d.location ? "from the device's messages" : "pick one of the locations devices' messages report, or give the device type a location field";
}

async function saveLocation(value) {
  const d = state.device;
  try {
    Object.assign(d, await api("PUT", "devices/" + d.id, { location: value }));
    state.devInfo.set(d.id, d);
    renderDevicePage();
    $("device-msg").textContent = value ? "location saved" : d.location ? "location back to the one from the messages" : "location cleared";
  } catch (e) {
    $("device-msg").textContent = "not saved: " + e.message;
    fillDeviceLocation(d);
  }
}
$("device-location").addEventListener("change", () => saveLocation($("device-location").value || null));

// MQTT filter match, as on the server.
function topicMatchesFilter(filter, topic) {
  const f = filter.split("/"), t = topic.split("/");
  for (let i = 0; i < f.length; i++) {
    if (f[i] === "#") return true;
    if (i >= t.length || (f[i] !== "+" && f[i] !== t[i])) return false;
  }
  return f.length === t.length;
}

// Device widgets and the device list are not fed by the live stream, which
// carries topic readings only: in live mode, reload them every 30 seconds
// so status (online/offline) keeps up (F5, G3). Line charts of devices are
// left alone, as redrawing them would flicker.
setInterval(async () => {
  if (state.range.mode !== "live" || document.hidden) return;
  if (state.view === "devices") {
    try {
      devList = await api("GET", "devices");
      renderDeviceList();
    } catch {}
    return;
  }
  const [from, to] = windowNow();
  for (const rt of state.charts) {
    if (rt.refresh && rt.spec.type) rt.refresh(from, to);
  }
}, 30000);
