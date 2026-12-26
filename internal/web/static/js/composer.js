class AttacheComposer extends HTMLElement {
  connectedCallback() {
    this.form = this.querySelector("form");
    this.input = this.querySelector("textarea");
    this.menu = this.querySelector(".slash-menu");
    if (!this.form || !this.input) return;

    this.input.addEventListener("input", () => this.updateSlashMenu());
    this.input.addEventListener("keydown", (e) => this.onKeyDown(e));
    this.menu?.addEventListener("click", (e) => {
      const btn = e.target.closest("button[data-command]");
      if (!btn) return;
      this.selectCommand(btn.dataset.command);
    });
    this.form.addEventListener("htmx:after:request", (e) => {
      const status = e.detail?.ctx?.response?.status ?? 200;
      const body = e.detail?.ctx?.text ?? "";
      if (status >= 200 && status < 400 && !body.includes('role="alert"')) {
        this.input.value = "";
        this.hideMenu();
      }
    });
  }

  onKeyDown(e) {
    if (e.key === "Escape") {
      this.hideMenu();
      return;
    }
    if (e.key === "Enter" && !e.shiftKey) {
      if (this.menu && !this.menu.hidden) {
        const first = this.menu.querySelector("li:not([hidden]) button[data-command]");
        if (first && this.input.value.trim() !== first.dataset.command) {
          e.preventDefault();
          this.selectCommand(first.dataset.command);
          return;
        }
      }
      e.preventDefault();
      if (this.input.value.trim() !== "") {
        this.form.requestSubmit();
      }
    }
  }

  updateSlashMenu() {
    if (!this.menu) return;
    const val = this.input.value;
    if (!val.startsWith("/") || val.includes(" ") || val.includes("\n")) {
      this.hideMenu();
      return;
    }
    const query = val.toLowerCase();
    let visible = 0;
    for (const li of this.menu.querySelectorAll("li")) {
      const cmd = li.querySelector("button")?.dataset.command?.toLowerCase() ?? "";
      const match = cmd.startsWith(query);
      li.hidden = !match;
      if (match) visible++;
    }
    this.menu.hidden = visible === 0;
  }

  selectCommand(cmd) {
    this.input.value = cmd;
    this.hideMenu();
    this.input.focus();
  }

  hideMenu() {
    if (this.menu) this.menu.hidden = true;
  }
}

customElements.define("attache-composer", AttacheComposer);
