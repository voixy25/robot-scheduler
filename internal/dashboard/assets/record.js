"use strict";
(() => {
  const $ = (s) => document.querySelector(s);
  const video = $("video"), placeholder = $("[data-placeholder]");
  const live = $("[data-live]"), fileInput = $("[data-file]");
  const btn = (a) => $(`[data-action=${a}]`);
  const status = $("[data-status]"), command = $("[data-command]");
  const runForm = $("[data-run]");
  const progress = $("progress"), timer = $("[data-timer]");
  let stream = null, recorder = null, chunks = [], clip = null, started = 0, tick = 0;

  const say = (text) => { status.textContent = text; };
  const setClip = (blob, name) => {
    clip = { blob, name };
    btn("upload").disabled = !blob || fileInput.disabled;
    if (blob) say(`${name}: ${(blob.size / 1048576).toFixed(1)} MB ready.`);
  };

  const pickType = () => ["video/mp4", "video/webm;codecs=vp9", "video/webm"]
    .find((t) => window.MediaRecorder && MediaRecorder.isTypeSupported(t)) || "";

  if (window.isSecureContext && navigator.mediaDevices && window.MediaRecorder) {
    live.hidden = false;
    $("[data-hint]").hidden = true;
  }

  btn("start").addEventListener("click", async () => {
    try {
      stream = await navigator.mediaDevices.getUserMedia({
        // No width/height: fixed landscape sizes make phones crop or stretch the portrait sensor.
        video: { facingMode: "environment" }, audio: false,
      });
      video.srcObject = stream;
      video.hidden = false; placeholder.hidden = true;
      btn("record").disabled = false; btn("start").disabled = true;
    } catch (err) {
      say(`Camera unavailable: ${err.message}`);
    }
  });

  btn("record").addEventListener("click", () => {
    const type = pickType();
    recorder = new MediaRecorder(stream, type ? { mimeType: type } : undefined);
    chunks = [];
    recorder.ondataavailable = (e) => { if (e.data.size) chunks.push(e.data); };
    recorder.onstop = () => {
      clearInterval(tick);
      const blobType = (recorder.mimeType || "video/webm").split(";")[0];
      const ext = blobType === "video/mp4" ? "mp4" : "webm";
      setClip(new Blob(chunks, { type: blobType }), `recording.${ext}`);
    };
    recorder.start(1000);
    started = Date.now();
    tick = setInterval(() => {
      const s = Math.floor((Date.now() - started) / 1000);
      timer.textContent = `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
    }, 500);
    btn("record").disabled = true; btn("stop").disabled = false;
    say("Recording…");
  });

  btn("stop").addEventListener("click", () => {
    recorder.stop();
    btn("record").disabled = false; btn("stop").disabled = true;
  });

  fileInput.addEventListener("change", () => {
    const f = fileInput.files[0];
    if (!f) return;
    video.srcObject = null;
    video.src = URL.createObjectURL(f);
    video.hidden = false; placeholder.hidden = true;
    setClip(f, f.name);
  });

  btn("upload").addEventListener("click", () => {
    if (!clip) return;
    const form = new FormData();
    form.append("video", clip.blob, clip.name);
    const xhr = new XMLHttpRequest();
    xhr.open("POST", "/uploads");
    xhr.upload.onprogress = (e) => { if (e.lengthComputable) progress.value = (100 * e.loaded) / e.total; };
    xhr.onload = () => {
      progress.hidden = true; btn("upload").disabled = false;
      if (xhr.status !== 200) { say(`Upload failed: ${xhr.responseText.trim()}`); return; }
      const res = JSON.parse(xhr.responseText);
      if (res.runnable) {
        say(`Uploaded ${res.file}.`);
        runForm.hidden = false;
        runForm.querySelector("input").value = res.file;
        return;
      }
      say(`Uploaded ${res.file}. Run this on the computer to schedule it for YOLO inference:`);
      command.textContent = res.command;
      command.hidden = false;
    };
    xhr.onerror = () => { progress.hidden = true; btn("upload").disabled = false; say("Upload failed: network error."); };
    runForm.hidden = true; command.hidden = true;
    progress.value = 0; progress.hidden = false; btn("upload").disabled = true;
    say("Uploading…");
    xhr.send(form);
  });
})();
