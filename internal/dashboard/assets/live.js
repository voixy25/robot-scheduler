// Live dashboard: one EventSource on /api/v1/events updates every [data-k]
// value and the trend charts. All text goes through textContent, never HTML,
// because labels and error messages come from the detector.
(() => {
  "use strict";
  const SVG = "http://www.w3.org/2000/svg";
  const MAX_SAMPLES = 300; // matches runstate.DefaultCapacity
  const TABLE_ROWS = 10;
  const MAX_BACKOFF_MS = 30000;
  const H = 120, PAD = { l: 34, r: 8, t: 8, b: 16 };
  // The viewBox tracks the rendered width, so 1 SVG unit = 1 CSS px and text never shrinks.
  const widthOf = (svg) => Math.max(160, Math.round(svg.getBoundingClientRect().width) || 320);

  const pageState = document.body.dataset.state;
  const pageLabel = document.body.dataset.runLabel || "";
  let samples = [];
  let hoverT = null; // timestamp under the pointer, shared by every trend chart

  // ---- formatting (mirrors templateFuncs in view.go) ----
  const na = (v) => v === null || v === undefined;
  const formats = {
    int: (v) => String(v ?? 0),
    num: (v) => String(v ?? 0),
    f1: (v) => Number(v ?? 0).toFixed(1),
    ms: (v, p) => (p.telemetry && p.telemetry.samples ? Number(v).toFixed(1) + " ms" : "n/a"),
    mib: (v) => (Number(v ?? 0) / 1048576).toFixed(1) + " MiB",
    c: (v) => (na(v) ? "n/a" : Number(v).toFixed(1) + " °C"),
    pct: (v) => (na(v) ? "n/a" : (Number(v) * 100).toFixed(0) + "%"),
    pct1: (v) => Number(v ?? 0).toFixed(1) + "%",
    text: (v) => (v ? String(v) : "—"),
    vec: (v, p) => (p.motion && p.motion.has_imu && Array.isArray(v) ? v.map((x) => Number(x).toFixed(2)).join(", ") : "—"),
  };
  const pick = (obj, path) => path.split(".").reduce((o, k) => (o == null ? undefined : o[k]), obj);

  // Mirrors statsView.DropRatePct / OverloadRatePct in view.go.
  const percentOf = (part, whole) => (whole > 0 ? (Number(part) * 100) / Number(whole) : 0);
  const withDerived = (p) => ({
    ...p,
    derived: {
      drop_rate_pct: percentOf(p.dropped, p.submitted),
      overload_rate_pct: percentOf(p.dropped_overload, p.submitted),
    },
  });

  // Mirrors tone() in view.go; thresholds come from the server via data-warn/data-bad.
  function toneOf(value, warn, bad) {
    if (value >= bad) return "bad";
    if (value >= warn) return "warn";
    return "";
  }

  function render(raw) {
    const p = withDerived(raw);
    for (const node of document.querySelectorAll("[data-k]")) {
      const f = formats[node.dataset.f || "int"] || formats.int;
      node.textContent = f(pick(p, node.dataset.k), p);
    }
    for (const node of document.querySelectorAll("[data-tone-k]")) {
      node.dataset.tone = toneOf(Number(pick(p, node.dataset.toneK)), Number(node.dataset.warn), Number(node.dataset.bad));
    }
    for (const seg of document.querySelectorAll("[data-seg]")) {
      const n = Number(p[seg.dataset.seg] ?? 0);
      seg.style.flexGrow = String(n);
      seg.title = seg.dataset.label + ": " + n;
    }
    renderSensors(p);
    // Mirrors imuActive in view.go.
    const hasIMU = Boolean(p.motion && p.motion.has_imu && String(p.motion.source || "").includes("imu"));
    for (const node of document.querySelectorAll("[data-imu]")) node.hidden = !hasIMU;
    for (const node of document.querySelectorAll("[data-no-imu]")) node.hidden = hasIMU;
    const raised = Boolean(p.motion_threshold && p.motion_threshold.raised_by_backpressure);
    for (const node of document.querySelectorAll("[data-raised]")) node.hidden = !raised;
    renderLabels(p.detections_by_label || []);
  }

  // Optional sensor rows hide when unavailable; one footer note names them.
  function renderSensors(p) {
    const missing = [];
    for (const node of document.querySelectorAll("[data-opt]")) {
      node.hidden = na(pick(p, node.dataset.opt));
      if (node.hidden) missing.push(node.dataset.name);
    }
    const note = document.querySelector("[data-sensor-note]");
    if (!note) return;
    note.hidden = missing.length === 0;
    note.textContent = missing.length ? missing.join(", ") + " unavailable" : "";
  }

  function renderLabels(labels) {
    const tbody = document.querySelector("[data-labels]");
    if (!tbody) return;
    const top = labels.reduce((m, l) => Math.max(m, l.count), 0);
    const rows = labels.length
      ? labels.map((l) => {
          const tr = row([l.label, String(l.count)]);
          tr.style.setProperty("--share", (top ? (l.count * 100) / top : 0).toFixed(1));
          return tr;
        })
      : [row(["No detections yet."], 2)];
    tbody.replaceChildren(...rows);
  }

  function row(cells, colspan) {
    const tr = document.createElement("tr");
    for (const text of cells) {
      const td = document.createElement("td");
      td.textContent = text;
      if (colspan) td.colSpan = colspan;
      tr.append(td);
    }
    return tr;
  }

  // ---- charts: small multiples, one y-axis each ----
  const charts = {
    queue: [{ key: "queue_depth", cls: "s1" }],
    latency: [{ key: "latency_p50_ms", cls: "s1", label: "p50" }, { key: "latency_p95_ms", cls: "s2", label: "p95" }],
    inflight: [{ key: "in_flight", cls: "s1" }],
    batch: [{ key: "batch_size", cls: "s1" }],
    inference: [{ key: "inference_ms", cls: "s1" }],
  };

  function svgNode(name, attrs, text) {
    const node = document.createElementNS(SVG, name);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    if (text !== undefined) node.textContent = text;
    return node;
  }

  const fmtValue = (v) => (na(v) ? "–" : Math.abs(v) >= 100 ? Number(v).toFixed(0) : Number(v).toFixed(1));

  function niceMax(v) {
    if (!(v > 0)) return 1;
    const p = Math.pow(10, Math.floor(Math.log10(v)));
    for (const m of [1, 2, 2.5, 5, 10]) if (v <= m * p) return m * p;
    return 10 * p;
  }

  // path draws one series, breaking the line wherever a value is null.
  function path(series, key, x, y) {
    let d = "", pen = false;
    series.forEach((s, i) => {
      const v = s[key];
      if (na(v)) { pen = false; return; }
      d += (pen ? "L" : "M") + x(i).toFixed(1) + " " + y(v).toFixed(1);
      pen = true;
    });
    return d;
  }

  function drawChart(fig) {
    const lines = charts[fig.dataset.chart];
    const svg = fig.querySelector("svg");
    if (!lines || !svg) return;
    const W = widthOf(svg);
    svg.setAttribute("viewBox", `0 0 ${W} ${H}`);
    const values = samples.flatMap((s) => lines.map((l) => s[l.key])).filter((v) => !na(v));
    const top = niceMax(Math.max(0, ...values));
    const n = Math.max(samples.length, 2);
    const x = (i) => PAD.l + (i * (W - PAD.l - PAD.r)) / (n - 1);
    const y = (v) => H - PAD.b - (v / top) * (H - PAD.t - PAD.b);
    const nodes = [
      svgNode("line", { class: "grid", x1: PAD.l, x2: W - PAD.r, y1: y(top), y2: y(top) }),
      svgNode("line", { class: "grid", x1: PAD.l, x2: W - PAD.r, y1: y(top / 2), y2: y(top / 2) }),
      svgNode("line", { class: "axis", x1: PAD.l, x2: W - PAD.r, y1: y(0), y2: y(0) }),
      svgNode("text", { class: "tick", x: PAD.l - 4, y: y(top) + 4, "text-anchor": "end" }, fmtValue(top)),
      svgNode("text", { class: "tick", x: PAD.l - 4, y: y(0) + 4, "text-anchor": "end" }, "0"),
      svgNode("text", { class: "tick", x: PAD.l, y: H - 2 }, samples.length ? `−${samples.length - 1}s` : ""),
      svgNode("text", { class: "tick", x: W - PAD.r, y: H - 2, "text-anchor": "end" }, "now"),
    ];
    if (!samples.length) nodes.push(svgNode("text", { class: "tick", x: W / 2, y: H / 2, "text-anchor": "middle" }, "Waiting for samples…"));
    for (const l of lines) {
      nodes.push(svgNode("path", { class: "line " + l.cls, d: path(samples, l.key, x, y) }));
      const last = samples.length ? samples[samples.length - 1][l.key] : null;
      if (!na(last)) {
        nodes.push(svgNode("circle", { class: "dot " + l.cls, cx: x(samples.length - 1), cy: y(last), r: 4 }));
        if (l.label) nodes.push(svgNode("text", { class: "direct", x: x(samples.length - 1) - 8, y: y(last) - 7, "text-anchor": "end" }, l.label));
      }
    }
    const hover = svgNode("g", { class: "hover", visibility: "hidden" });
    hover.append(svgNode("line", { class: "crosshair", x1: 0, x2: 0, y1: PAD.t, y2: H - PAD.b }));
    for (const l of lines) hover.append(svgNode("circle", { class: "dot " + l.cls, r: 3.5, "data-key": l.key }));
    nodes.push(hover);
    svg.replaceChildren(...nodes);
    fig._scale = { x, y, n, lines, W };
    paintHover(fig);
  }

  const hoverIndex = () => (hoverT === null ? -1 : samples.findIndex((s) => s.t === hoverT));

  // paintHover moves one chart's crosshair to the shared hovered sample and
  // shows that sample's values in the caption (latest values otherwise).
  function paintHover(fig) {
    const scale = fig._scale;
    const svg = fig.querySelector("svg");
    const group = svg && svg.querySelector(".hover");
    if (!scale || !group) return;
    const i = hoverIndex();
    const latest = fig.querySelector("[data-latest]");
    fig.classList.toggle("hovering", i >= 0);
    if (i < 0) {
      group.setAttribute("visibility", "hidden");
      const s = samples[samples.length - 1];
      if (latest) latest.textContent = s ? scale.lines.map((l) => (l.label ? l.label + " " : "") + fmtValue(s[l.key])).join(" · ") : "";
      return;
    }
    const s = samples[i];
    const cx = scale.x(i);
    const cross = group.querySelector(".crosshair");
    cross.setAttribute("x1", cx);
    cross.setAttribute("x2", cx);
    for (const dot of group.querySelectorAll("circle")) {
      const v = s[dot.dataset.key];
      dot.setAttribute("visibility", na(v) ? "hidden" : "visible");
      if (!na(v)) { dot.setAttribute("cx", cx); dot.setAttribute("cy", scale.y(v)); }
    }
    group.setAttribute("visibility", "visible");
    if (latest) {
      latest.textContent = new Date(s.t).toLocaleTimeString() + " · " +
        scale.lines.map((l) => (l.label ? l.label + " " : "") + fmtValue(s[l.key])).join(" · ");
    }
  }

  function setHover(t) {
    if (t === hoverT) return;
    hoverT = t;
    for (const fig of document.querySelectorAll("figure.chart")) paintHover(fig);
  }

  // Hover on any chart moves the crosshair on every chart to the same sample.
  function attachHover(fig) {
    const svg = fig.querySelector("svg");
    svg.addEventListener("pointermove", (ev) => {
      if (!fig._scale || !samples.length) return;
      const { n, W } = fig._scale;
      const box = svg.getBoundingClientRect();
      const px = ((ev.clientX - box.left) / box.width) * W;
      const i = Math.max(0, Math.min(samples.length - 1, Math.round(((px - PAD.l) / (W - PAD.l - PAD.r)) * (n - 1))));
      setHover(samples[i].t);
    });
    // Touch lifts fire pointerleave at once; keep the crosshair until the next tap elsewhere.
    svg.addEventListener("pointerleave", (ev) => { if (ev.pointerType === "mouse") setHover(null); });
    document.addEventListener("pointerdown", (ev) => { if (!ev.target.closest || !ev.target.closest("figure.chart")) setHover(null); });
  }

  function renderTable() {
    const tbody = document.querySelector("[data-samples]");
    if (!tbody) return;
    const recent = samples.slice(-TABLE_ROWS).reverse();
    tbody.replaceChildren(...recent.map((s) => row([
      new Date(s.t).toLocaleTimeString(), String(s.queue_depth), fmtValue(s.latency_p50_ms), fmtValue(s.latency_p95_ms),
      String(s.in_flight), fmtValue(s.batch_size), fmtValue(s.inference_ms),
    ])));
  }

  function drawAll() {
    for (const fig of document.querySelectorAll("figure.chart")) drawChart(fig);
    renderTable();
  }

  function addSample(s) {
    if (!s || (samples.length && samples[samples.length - 1].t >= s.t)) return;
    samples = samples.concat([s]).slice(-MAX_SAMPLES);
    drawAll();
  }

  async function loadHistory() {
    try {
      const res = await fetch("/api/v1/timeseries", { cache: "no-store" });
      if (!res.ok) throw new Error("HTTP " + res.status);
      const json = await res.json();
      if (json.success && Array.isArray(json.data.samples)) samples = json.data.samples.slice(-MAX_SAMPLES);
    } catch (err) {
      setLive("offline", "History unavailable");
    }
    drawAll();
  }

  // ---- connection ----
  function setLive(state, text) {
    for (const node of document.querySelectorAll("[data-live]")) {
      node.dataset.live = state;
      node.textContent = state === "final" ? "Run complete" : text;
    }
  }

  let source = null, backoff = 1000, retryTimer = 0;

  function connect() {
    clearTimeout(retryTimer);
    source = new EventSource("/api/v1/events");
    setLive("connecting", "Connecting…");
    source.addEventListener("open", () => { backoff = 1000; setLive("live", "Live"); });
    source.addEventListener("stats", (ev) => {
      let p;
      try { p = JSON.parse(ev.data); } catch { return; }
      // A different run or state needs the server-rendered page (controls, player).
      if ((p.run_label || "") !== pageLabel || (pageState === "idle" && p.state !== "idle")) {
        location.reload();
        return;
      }
      setLive("live", "Live");
      render(p);
      addSample(p.sample);
    });
    source.addEventListener("finished", () => {
      source.close();
      setLive("final", "Final");
      if (pageState !== "finished") location.reload();
    });
    source.addEventListener("error", () => {
      if (source.readyState === EventSource.CONNECTING) {
        setLive("reconnecting", "Reconnecting…");
        return; // the browser retries on its own after the server's retry hint
      }
      // Closed for good (HTTP error, e.g. too many tabs): retry with backoff.
      setLive("offline", "Offline — retrying");
      retryTimer = setTimeout(connect, backoff);
      backoff = Math.min(backoff * 2, MAX_BACKOFF_MS);
    });
  }

  for (const fig of document.querySelectorAll("figure.chart")) attachHover(fig);
  let resizeFrame = 0;
  new ResizeObserver(() => {
    cancelAnimationFrame(resizeFrame);
    resizeFrame = requestAnimationFrame(drawAll);
  }).observe(document.querySelector(".charts") || document.body);
  loadHistory();
  if (pageState !== "finished") connect();
  window.addEventListener("pagehide", () => { if (source) source.close(); });
  // A page restored from the back/forward cache has a closed stream and stale values.
  window.addEventListener("pageshow", (ev) => { if (ev.persisted) location.reload(); });
})();
