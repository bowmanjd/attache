const banner = document.getElementById("reconnect-banner");

document.addEventListener("htmx:sse:error", () => {
  if (banner) banner.hidden = false;
});

document.addEventListener("htmx:sse:close", () => {
  if (banner) banner.hidden = false;
});

document.addEventListener("htmx:sse:after:connection", () => {
  if (banner) banner.hidden = true;
});

document.addEventListener("htmx:after:swap", (e) => {
  const dlg = e.target?.tagName === "DIALOG" ? e.target : e.detail?.target?.tagName === "DIALOG" ? e.detail.target : null;
  if (dlg && !dlg.open && dlg.innerHTML.trim() !== "" && typeof dlg.showModal === "function") {
    dlg.showModal();
  }
});

document.addEventListener("htmx:after:request", (e) => {
  const status = e.detail?.ctx?.response?.status ?? 200;
  const form = e.target?.closest?.("form[data-dialog-close-on-submit]");
  if (form && status >= 200 && status < 400) {
    form.closest("dialog")?.close();
  }
});

document.addEventListener("click", async (e) => {
  const openBtn = e.target.closest("[data-dialog-open]");
  if (openBtn) {
    const dlg = document.getElementById(openBtn.dataset.dialogOpen);
    if (dlg && typeof dlg.showModal === "function") {
      if (dlg.id === "rename-dialog") {
        const titleEl = document.getElementById("conversation-title");
        const input = dlg.querySelector('input[name="title"]');
        if (titleEl && input) input.value = titleEl.textContent.trim();
      }
      dlg.showModal();
    }
    return;
  }

  const closeBtn = e.target.closest("[data-dialog-close]");
  if (closeBtn) {
    closeBtn.closest("dialog")?.close();
    return;
  }

  const toggle = e.target.closest("[data-drawer-toggle]");
  if (toggle) {
    const sidebar = document.querySelector(".sidebar");
    if (sidebar) {
      sidebar.dataset.variant = sidebar.dataset.variant === "open" ? "" : "open";
    }
    return;
  }

  const copyBtn = e.target.closest("button[data-copy-code]");
  if (!copyBtn) return;
  const code = copyBtn.closest(".codeblock")?.querySelector("pre code, pre")?.textContent ?? "";
  if (!code) return;
  try {
    await navigator.clipboard.writeText(code);
    const prev = copyBtn.textContent;
    copyBtn.textContent = "Copied";
    setTimeout(() => {
      copyBtn.textContent = prev;
    }, 1500);
  } catch {
    // Clipboard unavailable on insecure context.
  }
});
