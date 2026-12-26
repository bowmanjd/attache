class AttacheComposer extends HTMLElement {
  connectedCallback() {
    this.form = this.querySelector("form");
    this.input = this.querySelector("textarea");
    this.slashMenu = this.querySelector(".slash-menu");
    if (!this.form || !this.input) return;

    this.sentHistory = [...this.querySelectorAll(".sent-history li")]
      .map((li) => li.textContent.trim())
      .filter(Boolean);
    this.historyIndex = -1;
    this.pendingText = "";

    this.input.addEventListener("input", () => this.onInput());
    this.input.addEventListener("keydown", (e) => this.onKeyDown(e));
    this.addEventListener("click", (e) => this.onMenuClick(e));

    this.form.addEventListener("htmx:before:request", () => {
      this.pendingText = this.input.value.trim();
    });
    this.form.addEventListener("htmx:after:request", (e) => {
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (status >= 200 && status < 400 && !body.includes('role="alert"')) {
        if (this.pendingText && !this.pendingText.startsWith("/")) {
          this.recordSentMessage(this.pendingText);
        }
        this.pendingText = "";
        this.historyIndex = -1;
        this.input.value = "";
        this.hideMenus();
      }
    });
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

  onKeyDown(e) {
    if (e.key === "Escape") return this.hideMenus();
    if (this.handleHistoryRecall(e)) return;

    if ((e.key === "Enter" || e.key === "Tab") && !e.shiftKey) {
      const firstMention = this.querySelector(".mention-menu:not([hidden]) li:not([hidden]) button[data-mention]");
      if (firstMention) {
        e.preventDefault();
        return this.selectMention(firstMention.dataset.mention);
      }
    }
    if (e.key === "Enter" && !e.shiftKey) {
      const firstCmd = this.slashMenu && !this.slashMenu.hidden
        ? this.slashMenu.querySelector("li:not([hidden]) button[data-command]")
        : null;
      if (firstCmd && this.input.value.trim() !== firstCmd.dataset.command) {
        e.preventDefault();
        return this.selectCommand(firstCmd.dataset.command);
      }
      e.preventDefault();
      if (this.input.value.trim() !== "") this.form.requestSubmit();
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
    if (!this.slashMenu) return;
    const val = this.input.value;
    if (!val.startsWith("/") || val.includes(" ") || val.includes("\n")) {
      this.slashMenu.hidden = true;
      return;
    }
    const query = val.toLowerCase();
    let visible = 0;
    for (const li of this.slashMenu.querySelectorAll("li")) {
      const match = (li.querySelector("button")?.dataset.command?.toLowerCase() ?? "").startsWith(query);
      li.hidden = !match;
      if (match) visible++;
    }
    this.slashMenu.hidden = visible === 0;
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
    if (!token) {
      menu.hidden = true;
      return;
    }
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
    this.input.value = cmd;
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
    if (this.slashMenu) this.slashMenu.hidden = true;
    const mentionMenu = this.querySelector(".mention-menu");
    if (mentionMenu) mentionMenu.hidden = true;
  }
}

customElements.define("attache-composer", AttacheComposer);
