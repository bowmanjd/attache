class AttacheComposer extends HTMLElement {
  connectedCallback() {
    this.form = this.querySelector("form");
    this.input = this.querySelector("textarea");
    this.menu = this.querySelector(".slash-menu");
    this.previews = this.querySelector(".attachment-previews");
    this.sendBtn = this.querySelector('button[type="submit"]');
    this.pending = 0;
    this.menuIndex = 0;
    if (!this.form || !this.input) return;

    const filesInp = this.querySelector('input[data-upload="files"]');
    const camInp = this.querySelector('input[data-upload="camera"]');
    this.querySelector('[data-action="pick-files"]')?.addEventListener("click", () => filesInp?.click());
    this.querySelector('[data-action="capture-photo"]')?.addEventListener("click", () => camInp?.click());
    for (const inp of [filesInp, camInp]) {
      inp?.addEventListener("change", () => {
        if (inp.files?.length) this.uploadFiles(inp.files);
        inp.value = "";
      });
    }

    this.input.addEventListener("input", () => this.updateSlashMenu());
    this.input.addEventListener("keydown", (e) => this.onKeyDown(e));
    this.input.addEventListener("paste", (e) => this.onPaste(e));
    this.addEventListener("dragover", (e) => {
      if (e.dataTransfer?.types?.includes("Files")) { e.preventDefault(); this.dataset.variant = "dragover"; }
    });
    this.addEventListener("dragleave", (e) => { if (!this.contains(e.relatedTarget)) this.dataset.variant = ""; });
    this.addEventListener("drop", (e) => {
      this.dataset.variant = "";
      const imgs = [...(e.dataTransfer?.files ?? [])].filter((f) => f.type.startsWith("image/"));
      if (imgs.length) { e.preventDefault(); this.uploadFiles(imgs); }
    });
    this.menu?.addEventListener("click", (e) => {
      const btn = e.target.closest("button[data-command]");
      if (btn) this.selectCommand(btn.dataset.command);
    });
    this.form.addEventListener("submit", (e) => { if (!this.canSubmit()) e.preventDefault(); });
    this.form.addEventListener("htmx:after:request", (e) => {
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (status >= 200 && status < 400 && !body.includes('role="alert"')) {
        this.input.value = "";
        this.clearAttachments();
        this.hideMenu();
      }
    });
    document.addEventListener("htmx:after:request", (e) => {
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (e.target?.closest?.("form[data-clear-composer]") && status >= 200 && status < 400 && !body.includes('role="alert"')) {
        this.input.value = "";
        this.clearAttachments();
        this.hideMenu();
      }
    });
  }

  canSubmit() {
    return this.pending === 0 && (this.input.value.trim() !== "" || Boolean(this.previews?.querySelector('input[name="attachment_ids"]')));
  }

  onPaste(e) {
    const imgs = [...(e.clipboardData?.items ?? [])].filter((i) => i.kind === "file" && i.type.startsWith("image/")).map((i) => i.getAsFile()).filter(Boolean);
    if (imgs.length) { e.preventDefault(); this.uploadFiles(imgs); }
  }

  async uploadFiles(list) {
    for (const file of [...list].filter((f) => !f.type || f.type.startsWith("image/"))) {
      await this.uploadOne(file);
    }
  }

  async uploadOne(file) {
    if (!this.previews) return;
    const url = URL.createObjectURL(file);
    const li = document.createElement("li");
    const img = Object.assign(document.createElement("img"), { src: url, alt: file.name || "Attached image" });
    const status = Object.assign(document.createElement("span"), { textContent: "Uploading…" });
    const remove = Object.assign(document.createElement("button"), { type: "button", textContent: "×" });
    remove.setAttribute("aria-label", "Remove attachment");
    remove.addEventListener("click", () => { URL.revokeObjectURL(url); li.remove(); this.previews.hidden = !this.previews.children.length; });
    li.append(img, status, remove);
    this.previews.append(li);
    this.previews.hidden = false;

    this.setPending(this.pending + 1);
    try {
      const fd = new FormData();
      fd.append("file", file);
      const resp = await fetch("/api/v1/attachments", { method: "POST", body: fd });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok || !data.id) throw new Error(data?.error?.message || "Image upload failed.");
      if (!li.isConnected) return;
      li.append(Object.assign(document.createElement("input"), { type: "hidden", name: "attachment_ids", value: data.id }));
      status.textContent = `${Math.max(1, Math.round((data.size_bytes || file.size) / 1024))} KB`;
      this.showError("");
    } catch (err) {
      if (li.isConnected) { URL.revokeObjectURL(url); li.remove(); this.previews.hidden = !this.previews.children.length; }
      this.showError(err.message || "Image upload failed.");
    } finally {
      this.setPending(this.pending - 1);
    }
  }

  setPending(n) {
    this.pending = Math.max(0, n);
    if (this.sendBtn) this.sendBtn.disabled = this.pending > 0;
  }

  clearAttachments() {
    if (!this.previews) return;
    for (const img of this.previews.querySelectorAll("img")) { if (img.src.startsWith("blob:")) URL.revokeObjectURL(img.src); }
    this.previews.replaceChildren();
    this.previews.hidden = true;
  }

  showError(msg) {
    const el = document.getElementById("composer-error");
    if (!el) return;
    el.textContent = msg;
    el.hidden = !msg;
    if (msg) el.setAttribute("role", "alert");
    else el.removeAttribute("role");
  }

  visibleMenuButtons() {
    return this.menu ? [...this.menu.querySelectorAll("li:not([hidden]) button[data-command]")] : [];
  }

  onKeyDown(e) {
    if (e.key === "Escape") return this.hideMenu();
    const btns = this.menu && !this.menu.hidden ? this.visibleMenuButtons() : [];
    if (btns.length && (e.key === "ArrowDown" || e.key === "ArrowUp")) {
      e.preventDefault();
      this.menuIndex = (this.menuIndex + (e.key === "ArrowDown" ? 1 : -1) + btns.length) % btns.length;
      this.highlightMenu(btns);
      return;
    }
    if ((e.key === "Enter" && !e.shiftKey) || (e.key === "Tab" && btns.length)) {
      const picked = btns[this.menuIndex] || btns[0];
      if (picked && this.input.value.trim() !== picked.dataset.command) { e.preventDefault(); return this.selectCommand(picked.dataset.command); }
      if (e.key === "Enter") { e.preventDefault(); if (this.canSubmit()) this.form.requestSubmit(); }
    }
  }

  updateSlashMenu() {
    if (!this.menu) return;
    const val = this.input.value;
    if (!val.startsWith("/") || val.includes(" ") || val.includes("\n")) return this.hideMenu();
    const q = val.toLowerCase();
    for (const li of this.menu.querySelectorAll("li")) {
      li.hidden = !(li.querySelector("button")?.dataset.command?.toLowerCase() ?? "").startsWith(q);
    }
    const btns = this.visibleMenuButtons();
    this.menu.hidden = !btns.length;
    this.menuIndex = 0;
    this.highlightMenu(btns);
  }

  highlightMenu(btns) {
    for (const b of this.menu?.querySelectorAll("button[data-command]") ?? []) b.removeAttribute("aria-selected");
    btns[this.menuIndex]?.setAttribute("aria-selected", "true");
  }

  selectCommand(cmd) {
    this.input.value = cmd.startsWith("/skill:") ? cmd + " " : cmd;
    this.hideMenu();
    this.input.focus();
  }

  hideMenu() { if (this.menu) this.menu.hidden = true; }
}

customElements.define("attache-composer", AttacheComposer);
