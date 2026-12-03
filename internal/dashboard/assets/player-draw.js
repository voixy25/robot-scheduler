// Draw one playback frame with its boxes, status badge and staleness badge.
import { statusInfo } from "./player-timeline.js";

const BOX_COLOR = "#ffd125";
const BADGE_COLORS = Object.freeze({
  completed: "#0a7a1c",
  motion: "#4b5563",
  overload: "#b4410f",
  other: "#8b1d2c",
});
const STALE_COLOR = "#6b5a00";
const STALE_ALPHA = 0.55;
// Small frames are upscaled so boxes and badges stay legible over the picture.
const MIN_RENDER_WIDTH = 640;

/** Sizes canvas to an integer multiple of the frame, at least MIN_RENDER_WIDTH wide. */
export function fitCanvas(canvas, bitmap) {
  const factor = Math.max(1, Math.ceil(MIN_RENDER_WIDTH / bitmap.width));
  const width = bitmap.width * factor;
  const height = bitmap.height * factor;
  if (canvas.width !== width) canvas.width = width;
  if (canvas.height !== height) canvas.height = height;
}

function scale(ctx) {
  return Math.max(1, ctx.canvas.width / 480);
}

function drawBadge(ctx, text, x, y, background, alignRight) {
  const s = scale(ctx);
  const pad = 4 * s;
  ctx.font = `600 ${Math.round(11 * s)}px system-ui, sans-serif`;
  const width = ctx.measureText(text).width + pad * 2;
  const height = 16 * s;
  const left = alignRight ? x - width : x;
  ctx.fillStyle = background;
  ctx.fillRect(left, y, width, height);
  ctx.fillStyle = "#ffffff";
  ctx.textBaseline = "middle";
  ctx.fillText(text, left + pad, y + height / 2);
}

function drawBox(ctx, box, stale, factor) {
  const s = scale(ctx);
  const [x0, y0, x1, y1] = box.box.map(v => v * factor);
  const w = Math.max(0, x1 - x0);
  const h = Math.max(0, y1 - y0);
  ctx.save();
  ctx.globalAlpha = stale ? STALE_ALPHA : 1;
  ctx.setLineDash(stale ? [6 * s, 4 * s] : []);
  ctx.lineWidth = 3 * s;
  ctx.strokeStyle = "#000000";
  ctx.strokeRect(x0, y0, w, h);
  ctx.lineWidth = 1.5 * s;
  ctx.strokeStyle = BOX_COLOR;
  ctx.strokeRect(x0, y0, w, h);
  ctx.setLineDash([]);
  const label = `${box.label} ${Math.round(box.score * 100)}%`;
  ctx.font = `${Math.round(10 * s)}px system-ui, sans-serif`;
  const textWidth = ctx.measureText(label).width + 6 * s;
  const tagHeight = 13 * s;
  const top = y0 >= tagHeight ? y0 - tagHeight : y0;
  ctx.fillStyle = stale ? STALE_COLOR : BOX_COLOR;
  ctx.fillRect(x0, top, textWidth, tagHeight);
  ctx.fillStyle = stale ? "#ffffff" : "#15200e";
  ctx.textBaseline = "middle";
  ctx.fillText(label, x0 + 3 * s, top + tagHeight / 2);
  ctx.restore();
}

/**
 * @param {CanvasRenderingContext2D} ctx sized by fitCanvas
 * @param {ImageBitmap} bitmap the raw capture frame
 * @param {{status: string, boxes: Array, stale: number}} overlay from overlayFor
 * @param {{badges: boolean, caption?: string}} options
 */
export function drawFrame(ctx, bitmap, overlay, options) {
  ctx.imageSmoothingEnabled = false;
  ctx.drawImage(bitmap, 0, 0, ctx.canvas.width, ctx.canvas.height);
  const factor = ctx.canvas.width / bitmap.width;
  for (const box of overlay.boxes) drawBox(ctx, box, overlay.stale > 0, factor);
  const s = scale(ctx);
  const margin = 6 * s;
  if (options.badges) {
    const info = statusInfo(overlay.status);
    drawBadge(ctx, info.badge, margin, margin, BADGE_COLORS[info.kind], false);
    if (overlay.stale > 0) {
      const unit = overlay.stale === 1 ? "frame" : "frames";
      drawBadge(ctx, `STALE (+${overlay.stale} ${unit})`, ctx.canvas.width - margin, margin, STALE_COLOR, true);
    }
  }
  if (options.caption) {
    // Bottom-right: the status badge holds top-left and boxes often start at the frame edge.
    drawBadge(ctx, options.caption, ctx.canvas.width - margin, ctx.canvas.height - margin - 16 * s, "rgba(0, 0, 0, 0.7)", true);
  }
}
