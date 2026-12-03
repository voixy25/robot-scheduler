// Paint the scrubber's status strip: one column per frame, colored by outcome.
import { statusInfo } from "./player-timeline.js";

// Read colors from CSS so the strip matches the legend swatches.
function palette(canvas) {
  const style = getComputedStyle(canvas);
  return {
    completed: style.getPropertyValue("--strip-completed").trim() || "#0aac23",
    motion: style.getPropertyValue("--strip-motion").trim() || "#4b5563",
    overload: style.getPropertyValue("--strip-overload").trim() || "#e76624",
    other: style.getPropertyValue("--strip-other").trim() || "#d03b52",
  };
}

/**
 * Columns are merged per device pixel; a pixel shows its most severe frame
 * (other > overload > motion > completed) so short drops stay visible.
 * @param {HTMLCanvasElement} canvas
 * @param {{frames: Array<{status: string}>}} model
 */
export function paintStrip(canvas, model) {
  const ratio = window.devicePixelRatio || 1;
  const width = Math.max(1, Math.round(canvas.clientWidth * ratio));
  const height = Math.max(1, Math.round(canvas.clientHeight * ratio));
  if (canvas.width !== width) canvas.width = width;
  if (canvas.height !== height) canvas.height = height;
  const ctx = canvas.getContext("2d");
  ctx.clearRect(0, 0, width, height);
  const n = model.frames.length;
  if (n === 0) return;
  const colors = palette(canvas);
  const rank = { completed: 0, motion: 1, overload: 2, other: 3 };
  const columns = new Array(width).fill(-1);
  model.frames.forEach((frame, i) => {
    const start = Math.floor((i * width) / n);
    const end = Math.max(start + 1, Math.floor(((i + 1) * width) / n));
    const kind = statusInfo(frame.status).kind;
    for (let x = start; x < end && x < width; x++) columns[x] = Math.max(columns[x], rank[kind]);
  });
  const kinds = Object.keys(rank);
  columns.forEach((r, x) => {
    if (r < 0) return;
    ctx.fillStyle = colors[kinds[r]];
    ctx.fillRect(x, 0, 1, height);
  });
}
