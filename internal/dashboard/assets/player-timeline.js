// Frame outcomes and the playback sequences derived from them. No DOM access.

// Badge text and scrubber category for each status from /playback/timeline.
export const STATUS = Object.freeze({
  completed: { badge: "COMPLETED", kind: "completed", text: "Completed" },
  forced: { badge: "FORCED", kind: "completed", text: "Completed (forced by max drop interval)" },
  motion: { badge: "DROPPED: MOTION", kind: "motion", text: "Dropped: below motion threshold" },
  overload: { badge: "DROPPED: OVERLOAD", kind: "overload", text: "Dropped: scheduler overload" },
  canceled: { badge: "DROPPED: CANCELED", kind: "other", text: "Dropped: canceled at shutdown" },
  rejected: { badge: "REJECTED", kind: "other", text: "Rejected by the scheduler" },
  failed: { badge: "FAILED", kind: "other", text: "Inference returned no result" },
  unknown: { badge: "NO DECISION", kind: "other", text: "No scheduler decision recorded" },
});

const FALLBACK_INTERVAL_MS = 100;

export function statusInfo(status) {
  return STATUS[status] ?? STATUS.unknown;
}

export function isKept(frame) {
  return frame.status === "completed" || frame.status === "forced";
}

function validFrame(frame) {
  return frame && Number.isFinite(frame.offset_ms) && typeof frame.status === "string" && Array.isArray(frame.boxes);
}

export async function loadTimeline(signal) {
  const response = await fetch("/playback/timeline", { signal });
  if (!response.ok) throw new Error("Timeline unavailable (HTTP " + response.status + ")");
  const body = await response.json();
  if (!Array.isArray(body?.frames) || !body.frames.every(validFrame)) throw new Error("Malformed timeline");
  return buildModel(body.frames);
}

// lastKept[i] is the index of the newest kept frame at or before i, or -1.
export function buildModel(frames) {
  const kept = [];
  const lastKept = new Int32Array(frames.length);
  let latest = -1;
  frames.forEach((frame, i) => {
    if (isKept(frame)) {
      kept.push(i);
      latest = i;
    }
    lastKept[i] = latest;
  });
  const first = frames[0]?.offset_ms ?? 0;
  const last = frames.at(-1)?.offset_ms ?? 0;
  // Session length includes the final frame's own interval.
  const span = frames.length > 1 ? ((last - first) * frames.length) / (frames.length - 1) : 0;
  const effectiveFPS = span > 0 ? (kept.length * 1000) / span : 0;
  return Object.freeze({ frames, kept, lastKept, effectiveFPS });
}

// A sequence lists the frame indices a mode plays and each one's start time in ms.
export function buildSequence(model, mode, timing) {
  if (mode !== "kept") {
    const indices = model.frames.map((_, i) => i);
    return Object.freeze({ indices, times: indices.map(i => model.frames[i].offset_ms) });
  }
  const indices = model.kept;
  if (timing === "original" || model.effectiveFPS <= 0) {
    const origin = indices.length ? model.frames[indices[0]].offset_ms : 0;
    return Object.freeze({ indices, times: indices.map(i => model.frames[i].offset_ms - origin) });
  }
  const interval = 1000 / model.effectiveFPS;
  return Object.freeze({ indices, times: indices.map((_, pos) => pos * interval) });
}

// How long the last frame of a sequence stays on screen before looping.
export function finalHold(sequence) {
  const { times } = sequence;
  return times.length > 1 ? Math.max(16, times.at(-1) - times.at(-2)) : FALLBACK_INTERVAL_MS;
}

// Boxes to draw on frame `index`. stale > 0 counts frames since those boxes were computed.
export function overlayFor(model, index, mode, hold) {
  const frame = model.frames[index];
  if (mode === "capture") return { status: frame.status, boxes: [], stale: 0, source: -1 };
  if (isKept(frame) || mode === "kept") return { status: frame.status, boxes: frame.boxes, stale: 0, source: index };
  const source = hold ? model.lastKept[index] : -1;
  if (source < 0) return { status: frame.status, boxes: [], stale: 0, source: -1 };
  return { status: frame.status, boxes: model.frames[source].boxes, stale: index - source, source };
}

// Position in `sequence` of the nearest frame with detections in direction dir (+1 or -1), or -1.
export function neighborDetection(model, sequence, pos, dir) {
  for (let p = pos + dir; p >= 0 && p < sequence.indices.length; p += dir) {
    const frame = model.frames[sequence.indices[p]];
    if (isKept(frame) && frame.boxes.length > 0) return p;
  }
  return -1;
}

// Position in `sequence` closest to original frame `index` (the first at or after it).
export function positionOf(sequence, index) {
  const pos = sequence.indices.findIndex(i => i >= index);
  return pos >= 0 ? pos : Math.max(0, sequence.indices.length - 1);
}
