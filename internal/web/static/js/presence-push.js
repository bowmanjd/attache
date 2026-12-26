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

document.addEventListener("click", async (e) => {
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
