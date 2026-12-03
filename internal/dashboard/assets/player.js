// Display an archived JPEG and its inference metadata together on the recorded clock.
(() => {
  const panel = document.querySelector("#player");
  if (!panel) return;
  const count = Number(panel.dataset.frameCount);
  const canvas = panel.querySelector("canvas");
  const ctx = canvas.getContext("2d");
  const tools = panel.querySelector(".player-tools");
  const toggle = tools.querySelector('[data-action="toggle"]');
  const restart = tools.querySelector('[data-action="restart"]');
  const slider = tools.querySelector("input");
  const position = tools.querySelector("[data-position]");
  const result = panel.querySelector("[data-result]");
  const links = Array.from(panel.querySelectorAll("nav a"));
  const labelDecoder = new TextDecoder();
  let view = panel.dataset.view;
  let playing = count > 1 && !matchMedia("(prefers-reduced-motion: reduce)").matches;
  let current = 0;
  let request;
  let timer;

  function updateControls() {
    toggle.textContent = playing ? "Pause" : "Play";
    toggle.disabled = slider.disabled = count < 2;
  }

  function start(index) {
    clearTimeout(timer);
    request?.abort();
    request = new AbortController();
    const signal = request.signal;
    let origin;
    let previousOffset;
    async function show(index) {
      let bitmap;
      try {
        const url = "/playback/frames/" + index + (view === "capture" ? "?view=capture" : "");
        const response = await fetch(url, { signal });
        if (!response.ok) throw new Error("Frame unavailable");
        bitmap = await createImageBitmap(await response.blob());
        if (signal.aborted) return;
        if (canvas.width !== bitmap.width) canvas.width = bitmap.width;
        if (canvas.height !== bitmap.height) canvas.height = bitmap.height;
        ctx.drawImage(bitmap, 0, 0);
        canvas.hidden = false;
        current = index;
        slider.value = String(index + 1);
        const headers = response.headers;
        const id = headers.get("X-Frame-ID");
        const label = "Frame " + (index + 1) + " / " + count;
        position.textContent = id === String(index + 1) ? label : label + " (ID " + id + ")";
        const detections = Number(headers.get("X-Detections"));
        const labelHeader = headers.get("X-Detection-Labels");
        // Fetch exposes HTTP header bytes as a string of byte values.
        const labels = labelHeader
          ? JSON.parse(labelDecoder.decode(Uint8Array.from(labelHeader, char => char.charCodeAt(0))))
          : [];
        if (view === "capture") {
          result.textContent = "";
        } else if (headers.get("X-Inferred") !== "true") {
          result.textContent = "No inference result for this frame.";
        } else {
          const summary = detections + (detections === 1 ? " detection" : " detections");
          result.textContent = labels.length ? summary + " · " + labels.join(", ") : summary;
        }
        if (!playing) return;
        const now = performance.now();
        const offset = Number(headers.get("X-Offset-Ns")) / 1e6;
        if (origin === undefined) origin = now - offset;
        if (index + 1 === count) {
          const hold = previousOffset === undefined ? 100 : Math.max(16, offset - previousOffset);
          timer = setTimeout(() => start(0), hold);
        } else {
          const next = Number(headers.get("X-Next-Offset-Ns")) / 1e6;
          timer = setTimeout(() => show(index + 1), Math.max(0, origin + next - now));
        }
        previousOffset = offset;
      } catch (error) {
        if (!signal.aborted) {
          playing = false;
          result.textContent = "Could not load frame " + (index + 1) + ". Use Play again to retry.";
          updateControls();
        }
      } finally {
        bitmap?.close();
      }
    }
    updateControls();
    show(index);
  }

  toggle.addEventListener("click", () => {
    playing = !playing;
    start(current);
  });
  restart.addEventListener("click", () => {
    playing = count > 1;
    start(0);
  });
  slider.max = String(count);
  slider.addEventListener("input", () => {
    playing = false;
    start(Number(slider.value) - 1);
  });
  for (const link of links) {
    link.addEventListener("click", event => {
      if (event.ctrlKey || event.shiftKey || event.altKey || event.metaKey || event.button !== 0) return;
      event.preventDefault();
      view = new URL(link.href).searchParams.get("view") === "capture" ? "capture" : "detections";
      history.replaceState(null, "", link.href);
      for (const item of links) item.removeAttribute("aria-current");
      link.setAttribute("aria-current", "page");
      start(current);
    });
  }
  tools.hidden = false;
  start(0);
})();
