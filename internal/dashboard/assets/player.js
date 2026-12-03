// Session playback: raw capture, full timeline with detections, or kept frames
// only, drawn client-side from raw frames plus /playback/timeline outcomes.
import {
  buildSequence, finalHold, loadTimeline, neighborDetection, overlayFor, positionOf, statusInfo,
} from "./player-timeline.js";
import { drawFrame, fitCanvas } from "./player-draw.js";
import { paintStrip } from "./player-strip.js";
import { download, exportMimeType, recordSequence } from "./player-export.js";

const MAX_LISTED_LABELS = 10;
const MODES = new Set(["capture", "detections", "kept"]);
const MODE_KEYS = { 1: "capture", 2: "detections", 3: "kept" };
// Controls that are not text entry; shortcuts still apply when they hold focus.
const NON_TEXT_INPUTS = new Set(["range", "checkbox", "radio", "button", "submit", "reset"]);

// isTyping reports focus in a control that needs the keys itself (text entry or an open menu).
// assign sets el[prop] only when it differs, so per-frame updates cause no DOM churn.
function assign(el, prop, value) {
  if (el[prop] !== value) el[prop] = value;
}

function isTyping(target) {
  if (target.isContentEditable || target.tagName === "TEXTAREA" || target.tagName === "SELECT") return true;
  return target.tagName === "INPUT" && !NON_TEXT_INPUTS.has(target.type);
}

// A control clicked with the mouse keeps focus; give the keys back to the player
// so Space does not re-click that button. Keyboard activation has detail 0.
function releaseMouseFocus(event) {
  const control = event.target.closest("button, input[type=checkbox]");
  if (control && event.detail > 0) control.blur();
}

async function fetchBitmap(index, signal) {
  const response = await fetch("/playback/frames/" + index + "?view=capture", { signal });
  if (!response.ok) throw new Error("Frame " + (index + 1) + " unavailable");
  return createImageBitmap(await response.blob());
}

function modeFromURL(href) {
  const view = new URL(href, location.href).searchParams.get("view");
  return MODES.has(view) ? view : "detections";
}

function keptCaption(sequence, pos) {
  return "Kept " + (pos + 1) + " / " + sequence.indices.length + " · Frame #" + (sequence.indices[pos] + 1);
}

// Returns a draw callback bound to one mode's settings, shared by the player and export.
// On screen the frame counter is an HTML overlay, so only export burns the caption in.
function renderer(model, sequence, mode, hold, burnCaption) {
  return (ctx, bitmap, pos) => {
    const overlay = overlayFor(model, sequence.indices[pos], mode, hold);
    const caption = burnCaption && mode === "kept" ? keptCaption(sequence, pos) : "";
    drawFrame(ctx, bitmap, overlay, { badges: mode !== "capture", caption });
  };
}

function describe(model, sequence, mode, hold, pos) {
  const index = sequence.indices[pos];
  const frame = model.frames[index];
  const total = model.frames.length;
  let position = mode === "kept" ? keptCaption(sequence, pos) : "Frame " + (index + 1) + " / " + total;
  if (frame.id !== index + 1) position += " (ID " + frame.id + ")";
  const overlay = overlayFor(model, index, mode, hold);
  const parts = [statusInfo(frame.status).text];
  if (overlay.stale > 0) {
    const unit = overlay.stale === 1 ? " frame" : " frames";
    const age = " (+" + overlay.stale + unit + ")";
    const n = overlay.boxes.length;
    parts.push(n === 0
      ? "last kept frame #" + (overlay.source + 1) + " had no detections" + age
      : "holding " + n + (n === 1 ? " box" : " boxes") + " from frame #" + (overlay.source + 1) + age);
  } else if (overlay.source >= 0) {
    const n = overlay.boxes.length;
    const labels = overlay.boxes.slice(0, MAX_LISTED_LABELS).map(b => b.label + " " + Math.round(b.score * 100) + "%");
    parts.push(n + (n === 1 ? " detection" : " detections") + (labels.length ? ": " + labels.join(", ") : ""));
  }
  return { position, result: parts.join(" · ") };
}

function init(panel) {
  const canvas = panel.querySelector(".monitor canvas");
  const ctx = canvas.getContext("2d");
  const tools = panel.querySelector(".player-tools");
  const options = panel.querySelector(".player-options");
  const find = selector => panel.querySelector(selector);
  const button = action => panel.querySelector('[data-action="' + action + '"]');
  const toggle = button("toggle");
  const restart = button("restart");
  const prev = button("prev-detection");
  const next = button("next-detection");
  const exportButton = button("export");
  const exportStatus = panel.querySelector("[data-export-status]");
  const slider = find('.scrubber input[type="range"]');
  const strip = find("[data-strip]");
  const position = find("[data-position]");
  const result = find("[data-result]");
  const hold = find('[data-option="hold"]');
  const timing = find('[data-option="timing"]');
  const links = Array.from(panel.querySelectorAll("nav a"));
  const mimeType = exportMimeType();

  let mode = MODES.has(panel.dataset.view) ? panel.dataset.view : "detections";
  let model;
  let sequence;
  let pos = 0;
  let playing = !matchMedia("(prefers-reduced-motion: reduce)").matches;
  let request;
  let timer;
  let upcoming; // prefetched next frame, closed if playback restarts first
  let exportJob;

  // updateControls runs on every frame, so it writes only values that changed:
  // rewriting an open <select>'s options makes the browser close or rebuild its menu.
  function updateControls() {
    const length = sequence.indices.length;
    const tooShort = length < 2;
    assign(toggle, "textContent", playing ? "Pause" : "Play");
    for (const control of [toggle, slider, restart]) assign(control, "disabled", tooShort);
    assign(prev, "disabled", neighborDetection(model, sequence, pos, -1) < 0);
    assign(next, "disabled", neighborDetection(model, sequence, pos, 1) < 0);
    assign(slider, "max", String(Math.max(1, length)));
    assign(strip, "hidden", mode !== "detections");
    for (const el of panel.querySelectorAll("[data-only]")) assign(el, "hidden", el.dataset.only !== mode);
    assign(timing.options[0], "textContent", "Effective FPS (" + model.effectiveFPS.toFixed(1) + ")");
    assign(exportButton, "textContent", exportJob ? "Cancel export" : "Export video");
    assign(exportButton, "disabled", !exportJob && (!mimeType || mode === "capture" || length === 0));
    let hint = "";
    if (!mimeType) hint = "This browser cannot record canvas video (MediaRecorder WebM).";
    else if (mode === "capture") hint = "Choose Full + Detections or Kept frames only to export.";
    assign(exportButton, "title", hint);
  }

  function rebuild() {
    const index = sequence ? sequence.indices[pos] ?? 0 : 0;
    sequence = buildSequence(model, mode, timing.value);
    pos = positionOf(sequence, index);
  }

  function start(from) {
    clearTimeout(timer);
    request?.abort();
    upcoming?.then(bitmap => bitmap.close(), () => {});
    upcoming = undefined;
    request = new AbortController();
    const signal = request.signal;
    const seq = sequence;
    const draw = renderer(model, seq, mode, hold.checked, false);
    const at = p => seq.times[p] - seq.times[0];
    const load = p => {
      const pending = fetchBitmap(seq.indices[p], signal);
      pending.catch(() => {}); // handled when shown
      return pending;
    };
    let origin;
    async function show(p, pending) {
      let bitmap;
      try {
        bitmap = await pending;
        if (pending === upcoming) upcoming = undefined;
        if (signal.aborted) return;
        fitCanvas(canvas, bitmap);
        draw(ctx, bitmap, p);
        canvas.hidden = false;
        pos = p;
        const text = describe(model, seq, mode, hold.checked, p);
        slider.value = String(p + 1);
        slider.setAttribute("aria-valuetext", text.position + ", " + statusInfo(model.frames[seq.indices[p]].status).text);
        position.textContent = text.position;
        result.textContent = text.result;
        updateControls();
        if (!playing) return;
        const now = performance.now();
        if (origin === undefined) origin = now - at(p);
        if (p + 1 === seq.indices.length) {
          timer = setTimeout(() => start(0), finalHold(seq));
        } else {
          const following = load(p + 1);
          upcoming = following;
          timer = setTimeout(() => show(p + 1, following), Math.max(0, origin + at(p + 1) - now));
        }
      } catch (error) {
        if (signal.aborted) return;
        playing = false;
        result.textContent = (error instanceof Error ? error.message : "Frame unavailable") + ". Use Play again to retry.";
        updateControls();
      } finally {
        bitmap?.close();
      }
    }
    updateControls();
    if (seq.indices.length === 0) {
      canvas.hidden = true;
      position.textContent = "Kept 0 / 0";
      result.textContent = "No frame completed inference in this session.";
      return;
    }
    show(from, load(from));
  }

  function jump(dir) {
    const target = neighborDetection(model, sequence, pos, dir);
    if (target < 0) return;
    playing = false;
    start(target);
  }

  function step(dir) {
    const target = Math.max(0, Math.min(sequence.indices.length - 1, pos + dir));
    if (target === pos && !playing) return;
    playing = false;
    start(target);
  }

  // Keyboard shortcuts stay out of the way of typing and of native button/link activation.
  // Only while the player is on screen, so Space/arrows still scroll the rest of the page.
  let inView = false;
  new IntersectionObserver(([entry]) => { inView = entry.isIntersecting; }).observe(panel);

  function onKey(event) {
    const target = event.target;
    if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey || event.repeat) return;
    if (isTyping(target)) return;
    if (!panel.contains(target) && !(target === document.body && inView)) return;
    if (event.key === " " && event.shiftKey) return;
    if (!sequence || sequence.indices.length === 0) return;
    if (event.key === " ") {
      // Buttons, links and checkboxes still focused here were reached by keyboard: keep native Space.
      if (target.closest("button, a, summary, input[type=checkbox]")) return;
      event.preventDefault();
      toggle.click();
    } else if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
      if (target === slider && !event.shiftKey) return; // the range input steps natively
      event.preventDefault();
      const dir = event.key === "ArrowLeft" ? -1 : 1;
      if (event.shiftKey) jump(dir);
      else step(dir);
    } else if (MODE_KEYS[event.key] && !event.shiftKey) {
      const link = links.find(item => modeFromURL(item.href) === MODE_KEYS[event.key]);
      if (link && modeFromURL(link.href) !== mode) selectMode(link);
    }
  }

  async function toggleExport() {
    if (exportJob) {
      exportJob.abort();
      return;
    }
    const job = new AbortController();
    exportJob = job;
    const label = mode === "kept" ? "kept-frames" : "full-detections";
    const seq = sequence;
    updateControls();
    exportStatus.textContent = "Recording 0%. Keep this tab visible.";
    try {
      const blob = await recordSequence({
        sequence: seq,
        finalHoldMS: finalHold(seq),
        fetchBitmap,
        fit: fitCanvas,
        draw: renderer(model, seq, mode, hold.checked, true),
        onProgress: f => { exportStatus.textContent = "Recording " + Math.round(f * 100) + "%. Keep this tab visible."; },
        signal: job.signal,
      });
      download(blob, "session-" + label + ".webm");
      exportStatus.textContent = "Saved session-" + label + ".webm (" + (blob.size / 1e6).toFixed(1) + " MB).";
    } catch (error) {
      exportStatus.textContent = job.signal.aborted
        ? "Export canceled."
        : "Export failed: " + (error instanceof Error ? error.message : "unknown error");
    } finally {
      exportJob = undefined;
      updateControls();
    }
  }

  function selectMode(link) {
    mode = modeFromURL(link.href);
    history.replaceState(null, "", link.href);
    for (const item of links) item.removeAttribute("aria-current");
    link.setAttribute("aria-current", "page");
    rebuild();
    start(pos);
    paintStrip(strip, model);
  }

  function bind() {
    toggle.addEventListener("click", () => { playing = !playing; start(pos); });
    restart.addEventListener("click", () => { playing = sequence.indices.length > 1; start(0); });
    prev.addEventListener("click", () => jump(-1));
    next.addEventListener("click", () => jump(1));
    slider.addEventListener("input", () => { playing = false; start(Number(slider.value) - 1); });
    hold.addEventListener("change", () => start(pos));
    panel.addEventListener("click", releaseMouseFocus);
    // A select keeps keyboard focus after a pick and swallows Space/arrows, so always release it.
    timing.addEventListener("change", () => { timing.blur(); rebuild(); start(pos); });
    exportButton.addEventListener("click", toggleExport);
    document.addEventListener("keydown", onKey);
    new ResizeObserver(() => paintStrip(strip, model)).observe(strip);
    for (const link of links) {
      link.addEventListener("click", event => {
        if (event.ctrlKey || event.shiftKey || event.altKey || event.metaKey || event.button !== 0) return;
        event.preventDefault();
        selectMode(link);
      });
    }
  }

  loadTimeline()
    .then(loaded => {
      model = loaded;
      rebuild();
      playing = playing && sequence.indices.length > 1;
      bind();
      tools.hidden = options.hidden = false;
      start(pos);
      paintStrip(strip, model);
      if (!mimeType) exportStatus.textContent = "Export needs MediaRecorder WebM support (Chrome, Edge or Firefox).";
    })
    .catch(error => {
      result.textContent = "Could not load the session timeline (" + (error instanceof Error ? error.message : "unknown error") + "). Reload the page to retry.";
    });
}

const panel = document.querySelector("#player");
if (panel) init(panel);
