// Record a playback sequence from an offscreen canvas to a WebM file in the browser.
const MIME_TYPES = ["video/webm;codecs=vp9", "video/webm;codecs=vp8", "video/webm"];
const PREFETCH = 6;
const BITS_PER_SECOND = 4_000_000;

/** @returns {string} a supported WebM MIME type, or "" when export is unavailable */
export function exportMimeType() {
  if (typeof MediaRecorder === "undefined" || typeof HTMLCanvasElement.prototype.captureStream !== "function") return "";
  return MIME_TYPES.find(type => MediaRecorder.isTypeSupported(type)) ?? "";
}

function sleep(ms, signal) {
  return new Promise((resolve, reject) => {
    if (signal.aborted) return reject(signal.reason);
    const timer = setTimeout(resolve, Math.max(0, ms));
    signal.addEventListener("abort", () => { clearTimeout(timer); reject(signal.reason); }, { once: true });
  });
}

function stopped(recorder) {
  return new Promise((resolve, reject) => {
    recorder.addEventListener("stop", resolve, { once: true });
    recorder.addEventListener("error", event => reject(event.error ?? new Error("Recording failed")), { once: true });
  });
}

/**
 * Plays `sequence` in real time onto a private canvas and records it.
 * @param {{
 *   sequence: {indices: number[], times: number[]},
 *   finalHoldMS: number,
 *   fetchBitmap: (index: number, signal: AbortSignal) => Promise<ImageBitmap>,
 *   fit: (canvas: HTMLCanvasElement, bitmap: ImageBitmap) => void,
 *   draw: (ctx: CanvasRenderingContext2D, bitmap: ImageBitmap, pos: number) => void,
 *   onProgress: (fraction: number) => void,
 *   signal: AbortSignal,
 * }} job
 * @returns {Promise<Blob>}
 */
export async function recordSequence(job) {
  const { sequence, signal } = job;
  const mimeType = exportMimeType();
  if (!mimeType) throw new Error("Video export is not supported in this browser");
  if (sequence.indices.length === 0) throw new Error("No frames to export in this mode");
  const fetches = new Map();
  const prefetch = pos => {
    if (pos < sequence.indices.length && !fetches.has(pos)) fetches.set(pos, job.fetchBitmap(sequence.indices[pos], signal));
  };
  for (let pos = 0; pos < PREFETCH; pos++) prefetch(pos);

  const closeAll = () => {
    for (const pending of fetches.values()) pending.then(bitmap => bitmap.close(), () => {});
    fetches.clear();
  };
  let first;
  try {
    first = await fetches.get(0);
  } catch (error) {
    fetches.delete(0);
    closeAll();
    throw error;
  }
  const canvas = document.createElement("canvas");
  job.fit(canvas, first);
  const ctx = canvas.getContext("2d");
  job.draw(ctx, first, 0);

  // Prefer explicit frames (captureStream(0) + requestFrame); otherwise the
  // browser captures whenever the canvas changes.
  let stream = canvas.captureStream(0);
  let [track] = stream.getVideoTracks();
  const manual = typeof track.requestFrame === "function";
  if (!manual) {
    track.stop();
    stream = canvas.captureStream();
    [track] = stream.getVideoTracks();
  }
  const recorder = new MediaRecorder(stream, { mimeType, videoBitsPerSecond: BITS_PER_SECOND });
  const chunks = [];
  recorder.addEventListener("dataavailable", event => { if (event.data.size > 0) chunks.push(event.data); });
  const done = stopped(recorder);
  done.catch(() => {}); // awaited below on success; avoid an unhandled rejection after a cancel
  recorder.start(1000);
  const startedAt = performance.now();
  try {
    if (manual) track.requestFrame();
    first.close();
    fetches.delete(0);
    for (let pos = 1; pos < sequence.indices.length; pos++) {
      prefetch(pos + PREFETCH - 1);
      const bitmap = await fetches.get(pos);
      fetches.delete(pos);
      try {
        await sleep(startedAt + sequence.times[pos] - sequence.times[0] - performance.now(), signal);
        job.draw(ctx, bitmap, pos);
        if (manual) track.requestFrame();
      } finally {
        bitmap.close();
      }
      job.onProgress(pos / sequence.indices.length);
    }
    await sleep(job.finalHoldMS, signal);
    job.onProgress(1);
  } finally {
    if (recorder.state !== "inactive") recorder.stop();
    for (const track of stream.getTracks()) track.stop();
    closeAll();
  }
  await done;
  return new Blob(chunks, { type: "video/webm" });
}

export function download(blob, filename) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement("a");
  link.href = url;
  link.download = filename;
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}
