class AttacheComposer extends HTMLElement {
  readSentHistory() {
    this.sentHistory = [...this.querySelectorAll(".sent-history li")]
      .map((li) => li.textContent.trim())
      .filter(Boolean);
    this.historyIndex = -1;
  }

  connectedCallback() {
    this.form = this.querySelector("form");
    this.input = this.querySelector("textarea");
    this.menu = this.querySelector(".slash-menu");
    this.previews = this.querySelector(".attachment-previews");
    this.sendBtn = this.querySelector('button[type="submit"]');
    if (!this.form || !this.input) return;

    this.pending = 0;
    this.menuIndex = 0;
    this.readSentHistory();
    // The server sends a new list after messages are deleted.
    const sentList = this.querySelector(".sent-history");
    if (sentList) new MutationObserver(() => this.readSentHistory()).observe(sentList, { childList: true });
    this.pendingText = "";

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

    this.input.addEventListener("input", () => this.onInput());
    this.input.addEventListener("keydown", (e) => this.onKeyDown(e));
    this.input.addEventListener("paste", (e) => this.onPaste(e));
    this.addEventListener("click", (e) => this.onMenuClick(e));
    this.addEventListener("dragover", (e) => {
      if (e.dataTransfer?.types?.includes("Files")) { e.preventDefault(); this.dataset.variant = "dragover"; }
    });
    this.addEventListener("dragleave", (e) => { if (!this.contains(e.relatedTarget)) this.dataset.variant = ""; });
    this.addEventListener("drop", (e) => {
      this.dataset.variant = "";
      const imgs = [...(e.dataTransfer?.files ?? [])].filter((f) => f.type.startsWith("image/"));
      if (imgs.length) { e.preventDefault(); this.uploadFiles(imgs); }
    });

    this.form.addEventListener("submit", (e) => { if (!this.canSubmit()) e.preventDefault(); });
    // Buttons inside the form, such as Stop, send requests of their own.
    this.form.addEventListener("htmx:before:request", (e) => { if (e.target === this.form) this.pendingText = this.input.value.trim(); });
    this.form.addEventListener("htmx:after:request", (e) => {
      if (e.target !== this.form) return;
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (status >= 200 && status < 400 && !body.includes('role="alert"')) {
        if (this.pendingText && !this.pendingText.startsWith("/")) this.recordSentMessage(this.pendingText);
        this.pendingText = "";
        this.historyIndex = -1;
        this.input.value = "";
        this.clearAttachments();
        this.hideMenus();
      }
    });
    document.addEventListener("htmx:after:request", (e) => {
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (e.target?.closest?.("form[data-clear-composer]") && status >= 200 && status < 400 && !body.includes('role="alert"')) {
        this.input.value = "";
        this.clearAttachments();
        this.hideMenus();
      }
    });
  }

  canSubmit() {
    return this.pending === 0 && (this.input.value.trim() !== "" || Boolean(this.previews?.querySelector('input[name="attachment_ids"]')));
  }

  recordSentMessage(text) {
    if (this.sentHistory[this.sentHistory.length - 1] !== text) {
      this.sentHistory.push(text);
      if (this.sentHistory.length > 50) this.sentHistory.shift();
    }
  }

  onInput() {
    this.historyIndex = -1;
    this.updateSlashMenu();
    this.updateMentionMenu();
  }

  onMenuClick(e) {
    const cmdBtn = e.target.closest("button[data-command]");
    if (cmdBtn) return this.selectCommand(cmdBtn.dataset.command);
    const mentionBtn = e.target.closest("button[data-mention]");
    if (mentionBtn) this.selectMention(mentionBtn.dataset.mention);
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
    if (e.key === "Escape") return this.hideMenus();
    if (this.handleHistoryRecall(e)) return;

    if ((e.key === "Enter" || e.key === "Tab") && !e.shiftKey) {
      const firstMention = this.querySelector(".mention-menu:not([hidden]) li:not([hidden]) button[data-mention]");
      if (firstMention) { e.preventDefault(); return this.selectMention(firstMention.dataset.mention); }
    }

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

  handleHistoryRecall(e) {
    if (this.sentHistory.length === 0) return false;
    if (e.key === "ArrowUp" && (this.input.value === "" || this.historyIndex >= 0)) {
      e.preventDefault();
      this.historyIndex = this.historyIndex < 0 ? this.sentHistory.length - 1 : Math.max(0, this.historyIndex - 1);
      this.setInputValue(this.sentHistory[this.historyIndex]);
      return true;
    }
    if (e.key === "ArrowDown" && this.historyIndex >= 0) {
      e.preventDefault();
      if (this.historyIndex < this.sentHistory.length - 1) {
        this.historyIndex++;
        this.setInputValue(this.sentHistory[this.historyIndex]);
      } else {
        this.historyIndex = -1;
        this.setInputValue("");
      }
      return true;
    }
    return false;
  }

  setInputValue(val) {
    this.input.value = val;
    this.input.setSelectionRange(val.length, val.length);
    this.hideMenus();
  }

  updateSlashMenu() {
    if (!this.menu) return;
    const val = this.input.value;
    if (!val.startsWith("/") || val.includes(" ") || val.includes("\n")) { this.menu.hidden = true; return; }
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

  findMentionToken() {
    const caret = this.input.selectionStart ?? this.input.value.length;
    const match = this.input.value.slice(0, caret).match(/(?:^|\s)(@[\w-]*)$/);
    return match ? { start: caret - match[1].length, end: caret, query: match[1].toLowerCase() } : null;
  }

  updateMentionMenu() {
    const menu = this.querySelector(".mention-menu");
    if (!menu) return;
    const token = this.findMentionToken();
    if (!token) { menu.hidden = true; return; }
    let visible = 0;
    for (const li of menu.querySelectorAll("li")) {
      const btn = li.querySelector("button[data-mention]");
      const handle = btn?.dataset.mention?.toLowerCase() ?? "";
      const label = btn?.textContent?.toLowerCase() ?? "";
      const match = handle.startsWith(token.query) || label.includes(token.query.slice(1));
      li.hidden = !match;
      if (match) visible++;
    }
    menu.hidden = visible === 0;
  }

  selectCommand(cmd) {
    this.input.value = cmd.startsWith("/skill:") ? cmd + " " : cmd;
    this.hideMenus();
    this.input.focus();
  }

  selectMention(handle) {
    const token = this.findMentionToken();
    const val = this.input.value;
    if (token) {
      const insert = handle + " ";
      this.input.value = val.slice(0, token.start) + insert + val.slice(token.end);
      this.input.setSelectionRange(token.start + insert.length, token.start + insert.length);
    } else {
      this.input.value = val + (val && !val.endsWith(" ") ? " " : "") + handle + " ";
    }
    this.hideMenus();
    this.input.focus();
  }

  hideMenus() {
    if (this.menu) this.menu.hidden = true;
    const mentionMenu = this.querySelector(".mention-menu");
    if (mentionMenu) mentionMenu.hidden = true;
  }
}

customElements.define("attache-composer", AttacheComposer);
