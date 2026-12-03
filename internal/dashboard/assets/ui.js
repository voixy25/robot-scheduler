// Small page affordances that are not tied to live data: copy-to-clipboard
// buttons next to commands ([data-copy] copies the sibling [data-copy-source]).
(() => {
  "use strict";
  const FEEDBACK_MS = 1500;

  async function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return;
    }
    // Plain-HTTP fallback (the dashboard is often opened by LAN address).
    const area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.append(area);
    area.select();
    const ok = document.execCommand("copy");
    area.remove();
    if (!ok) throw new Error("copy command refused");
  }

  function flash(button, text) {
    const original = button.dataset.label || button.textContent;
    button.dataset.label = original;
    button.textContent = text;
    clearTimeout(button._resetTimer);
    button._resetTimer = setTimeout(() => { button.textContent = original; }, FEEDBACK_MS);
  }

  for (const button of document.querySelectorAll("[data-copy]")) {
    const source = button.parentElement && button.parentElement.querySelector("[data-copy-source]");
    if (!source) continue;
    button.addEventListener("click", async () => {
      try {
        await copyText(source.textContent.trim());
        flash(button, "Copied");
      } catch {
        flash(button, "Select & copy");
      }
    });
  }
})();
