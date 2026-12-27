import RFB from "/static/vendor/novnc/core/rfb.js";
import KeyTable from "/static/vendor/novnc/core/input/keysym.js";
import keysyms from "/static/vendor/novnc/core/input/keysymdef.js";

class AttacheNoVNC extends HTMLElement {
  connectedCallback() {
    this.stage = this.querySelector("[data-vnc-stage]");
    this.stateEl = this.querySelector("[data-vnc-state]");
    this.zoomBtn = this.querySelector("[data-vnc-zoom]");
    this.kbBtn = this.querySelector("[data-vnc-keyboard]");
    this.pasteBtn = this.querySelector("[data-vnc-paste]");
    this.copyBtn = this.querySelector("[data-vnc-copy]");
    this.kbInput = this.querySelector(".vnc-keyboard-input");
    this.reconnectBtn = this.querySelector("[data-vnc-reconnect]");
    if (!this.stage) return;

    this.rfb = null;
    this.zoomed = false;
    this.pinchStartDist = 0;

    this.zoomBtn?.addEventListener("click", () => this.setZoomed(!this.zoomed));
    this.reconnectBtn?.addEventListener("click", () => this.connect());
    this.kbBtn?.addEventListener("click", () => this.openKeyboard());
    this.pasteBtn?.addEventListener("click", () => this.pasteFromClipboard());
    this.copyBtn?.addEventListener("click", () => this.copyFromRemote());
    this.bindKeyboardInput();
    this.bindPaste();
    this.bindMacShortcuts();
    this.bindPinchZoom();

    if (this.hasAttribute("auto-connect")) {
      this.connect();
    }
  }

  disconnectedCallback() {
    this.disconnect();
  }

  get profile() {
    return (this.getAttribute("profile") || "").trim();
  }

  get conversationId() {
    return (this.getAttribute("conversation-id") || "").trim();
  }

  wsURL() {
    const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
    const base = `${proto}//${window.location.host}/ws/browser/${encodeURIComponent(this.profile)}`;
    return this.conversationId ? `${base}?conversation_id=${encodeURIComponent(this.conversationId)}` : base;
  }

  setStatus(text) {
    if (this.stateEl) this.stateEl.textContent = text;
  }

  showError(msg) {
    const box = this.closest(".browser-panel, .browser-page")?.querySelector("[data-browser-error]");
    if (!box) return;
    box.textContent = msg || "";
    box.hidden = !msg;
  }

  connect() {
    if (!this.profile || !this.stage) return;
    if (this.rfb) return;

    this.showError("");
    this.setStatus("Connecting…");
    if (this.reconnectBtn) this.reconnectBtn.hidden = true;

    const opts = { wsProtocols: ["binary"] };
    const password = this.dataset.vncPassword || "";
    if (password) {
      opts.credentials = { password };
    }
    const rfb = new RFB(this.stage, this.wsURL(), opts);
    rfb.viewOnly = !this.hasAttribute("driving");
    rfb.scaleViewport = !this.zoomed;
    rfb.clipViewport = false;
    rfb.resizeSession = false;
    rfb.focusOnClick = true;

    rfb.addEventListener("connect", () => {
      if (!this.starting) this.setStatus(rfb.viewOnly ? "Watching (view-only)" : "Driving");
      if (!rfb.viewOnly) rfb.focus({ preventScroll: true });
    });

    rfb.addEventListener("disconnect", (e) => {
      if (this.rfb === rfb) this.rfb = null;
      this.setStatus(e?.detail?.clean ? "Disconnected" : "Connection lost");
      if (this.reconnectBtn) this.reconnectBtn.hidden = false;
    });

    rfb.addEventListener("clipboard", (e) => {
      if (!rfb.viewOnly) this.receiveRemoteText(e.detail.text);
    });

    rfb.addEventListener("securityfailure", () => {
      this.showError("Browser display rejected the connection.");
    });

    this.rfb = rfb;
  }

  disconnect() {
    if (!this.rfb) return;
    const old = this.rfb;
    this.rfb = null;
    try {
      old.disconnect();
    } catch {
      // Ignore disconnect errors when already closed.
    }
    this.setStatus("Disconnected");
    if (this.reconnectBtn) this.reconnectBtn.hidden = false;
  }

  setDriving(active) {
    if (active) this.setAttribute("driving", "");
    else this.removeAttribute("driving");
    if (this.rfb) {
      this.rfb.viewOnly = !active;
      this.setStatus(active ? "Driving" : "Watching (view-only)");
      if (active) this.rfb.focus({ preventScroll: true });
    }
  }

  setZoomed(zoomed) {
    this.zoomed = Boolean(zoomed);
    this.stage.dataset.variant = this.zoomed ? "zoomed" : "";
    if (this.rfb) this.rfb.scaleViewport = !this.zoomed;
    if (this.zoomBtn) {
      this.zoomBtn.setAttribute("aria-pressed", String(this.zoomed));
      this.zoomBtn.textContent = this.zoomed ? "Fit screen" : "Zoom 1:1";
    }
  }

  openKeyboard() {
    if (this.rfb && !this.rfb.viewOnly) {
      this.rfb.focus({ preventScroll: true });
    }
    if (this.kbInput) {
      this.kbInput.value = "";
      this.kbInput.focus({ preventScroll: true });
    }
  }

  typeText(text) {
    if (!text || !this.rfb || this.rfb.viewOnly) return;
    const control = { "\n": KeyTable.XK_Return, "\t": KeyTable.XK_Tab };
    for (const ch of text) {
      const ks = control[ch] || keysyms.lookup(ch.codePointAt(0));
      if (ks) this.rfb.sendKey(ks);
    }
  }

  pasteText(text) {
    // Drop trailing line breaks so pasting a password does not submit the form.
    this.typeText(text.replace(/\r\n?/g, "\n").replace(/\n+$/, ""));
  }

  async receiveRemoteText(text) {
    if (!text) return;
    if (this.resolveCopy) {
      this.resolveCopy(text);
      return;
    }
    try {
      await navigator.clipboard.writeText(text);
      this.unsavedText = "";
      this.showCopied();
    } catch {
      this.unsavedText = text;
      this.showError("Your browser blocked the copy. Click Copy to finish it.");
    }
  }

  showCopied() {
    this.setStatus("Copied to your clipboard");
    setTimeout(() => {
      if (this.rfb && !this.rfb.viewOnly) this.setStatus("Driving");
    }, 2000);
  }

  sendCtrl(letter) {
    this.rfb.sendKey(KeyTable.XK_Control_L, "ControlLeft", true);
    this.rfb.sendKey(keysyms.lookup(letter.codePointAt(0)));
    this.rfb.sendKey(KeyTable.XK_Control_L, "ControlLeft", false);
  }

  requestRemoteCopy() {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        this.resolveCopy = null;
        reject(new Error("Nothing was copied. Select some text in the remote page first."));
      }, 1500);
      this.resolveCopy = (text) => {
        clearTimeout(timer);
        this.resolveCopy = null;
        resolve(text);
      };
      this.sendCtrl("c");
    });
  }

  async copyFromRemote() {
    this.showError("");
    if (!this.rfb || this.rfb.viewOnly) {
      this.showError("Click Drive the browser before copying.");
      return;
    }
    if (this.resolveCopy) return;
    const pending = this.unsavedText ? Promise.resolve(this.unsavedText) : this.requestRemoteCopy();
    let remoteError = null;
    pending.catch((err) => { remoteError = err; });
    try {
      // Safari only allows the write if it starts during the click, before the text arrives.
      const blob = pending.then((text) => new Blob([text], { type: "text/plain" }));
      await navigator.clipboard.write([new ClipboardItem({ "text/plain": blob })]);
      this.unsavedText = "";
      this.showCopied();
    } catch {
      await pending.catch(() => {});
      this.showError(remoteError?.message || "Your browser blocked clipboard access.");
    }
    this.rfb?.focus({ preventScroll: true });
  }

  // noVNC sends Cmd as Alt, so turn the common Mac shortcuts into Ctrl.
  bindMacShortcuts() {
    this.stage.addEventListener("keydown", (e) => {
      if (!this.rfb || this.rfb.viewOnly || !e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
      const letter = e.key.toLowerCase();
      if (!["a", "c", "x"].includes(letter)) return;
      e.preventDefault();
      e.stopPropagation();
      this.releaseModifiers(e);
      this.sendCtrl(letter);
    }, { capture: true });
  }

  async pasteFromClipboard() {
    this.showError("");
    if (!this.rfb || this.rfb.viewOnly) {
      this.showError("Click Drive the browser before pasting.");
      return;
    }
    try {
      this.pasteText(await navigator.clipboard.readText());
    } catch {
      this.showError("Your browser blocked clipboard access. Click the remote page, then press Ctrl+V or Cmd+V.");
    }
    this.rfb?.focus({ preventScroll: true });
  }

  // Keys still held down would turn typed text into shortcuts such as Ctrl+A.
  releaseModifiers(e) {
    const release = (keysym, ...codes) => {
      for (const code of codes) this.rfb.sendKey(keysym, code, false);
    };
    if (e.ctrlKey) {
      release(KeyTable.XK_Control_L, "ControlLeft");
      release(KeyTable.XK_Control_R, "ControlRight");
    }
    if (e.shiftKey) {
      release(KeyTable.XK_Shift_L, "ShiftLeft");
      release(KeyTable.XK_Shift_R, "ShiftRight");
    }
    if (e.metaKey) {
      // noVNC sends Cmd as Alt. Tapping Shift first stops Firefox opening its menu bar.
      this.rfb.sendKey(KeyTable.XK_Shift_L, "ShiftLeft");
      release(KeyTable.XK_Alt_L, "MetaLeft");
      release(KeyTable.XK_Super_L, "MetaRight");
    }
  }

  bindPaste() {
    if (!this.kbInput) return;
    let returnFocus = false;
    const restoreFocus = () => {
      if (returnFocus) this.rfb?.focus({ preventScroll: true });
      returnFocus = false;
    };

    // noVNC cancels every key press, which stops the paste event. Catch the
    // shortcut first and move focus to a real input so the browser will paste.
    this.stage.addEventListener("keydown", (e) => {
      if (!this.rfb || this.rfb.viewOnly || e.altKey) return;
      const isV = (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "v";
      const isShiftInsert = e.shiftKey && !e.ctrlKey && !e.metaKey && e.key === "Insert";
      if (!isV && !isShiftInsert) return;
      e.stopPropagation();
      this.releaseModifiers(e);
      returnFocus = true;
      this.kbInput.focus({ preventScroll: true });
    }, { capture: true });

    this.addEventListener("paste", (e) => {
      e.preventDefault();
      this.pasteText(e.clipboardData?.getData("text/plain") || "");
      restoreFocus();
    });
    this.kbInput.addEventListener("keyup", restoreFocus);
  }

  bindKeyboardInput() {
    if (!this.kbInput) return;
    this.kbInput.addEventListener("input", () => {
      const text = this.kbInput.value;
      this.kbInput.value = "";
      this.typeText(text);
    });
    this.kbInput.addEventListener("keydown", (e) => {
      if (!this.rfb || this.rfb.viewOnly) return;
      const special = {
        Backspace: KeyTable.XK_BackSpace,
        Enter: KeyTable.XK_Return,
        Tab: KeyTable.XK_Tab,
        Escape: KeyTable.XK_Escape,
      };
      if (e.key in special) {
        e.preventDefault();
        this.rfb.sendKey(special[e.key]);
      }
    });
  }

  bindPinchZoom() {
    const dist = (t) => Math.hypot(t[0].clientX - t[1].clientX, t[0].clientY - t[1].clientY);
    this.stage.addEventListener("touchstart", (e) => {
      if (e.touches.length === 2) this.pinchStartDist = dist(e.touches);
    }, { passive: true });
    this.stage.addEventListener("touchmove", (e) => {
      if (e.touches.length !== 2 || !this.pinchStartDist) return;
      const ratio = dist(e.touches) / this.pinchStartDist;
      if (ratio > 1.2 && !this.zoomed) {
        this.setZoomed(true);
        this.pinchStartDist = dist(e.touches);
      } else if (ratio < 0.85 && this.zoomed) {
        this.setZoomed(false);
        this.pinchStartDist = dist(e.touches);
      }
    }, { passive: true });
    this.stage.addEventListener("touchend", (e) => {
      if (e.touches.length < 2) this.pinchStartDist = 0;
    }, { passive: true });
  }

  async startDriving() {
    if (!this.profile) return;
    this.showError("");
    this.connect();
    this.starting = true;
    this.setStatus("Opening browser…");
    try {
      const payload = this.conversationId ? { conversation_id: this.conversationId } : {};
      const resp = await fetch(`/ui/browser/${encodeURIComponent(this.profile)}/drive`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (!resp.ok) {
        const text = await resp.text().catch(() => "");
        let msg = "";
        try {
          msg = JSON.parse(text)?.error?.message || "";
        } catch {
          msg = text.trim();
        }
        throw new Error(msg || "Could not start driving the browser.");
      }
      this.starting = false;
      this.setDriving(true);
    } catch (err) {
      this.starting = false;
      if (this.rfb) this.setStatus("Watching (view-only)");
      this.showError(err?.message || "Could not start driving the browser.");
    }
  }

  async handBack(note = "") {
    if (!this.profile) return;
    this.showError("");
    try {
      const payload = {};
      if (this.conversationId) payload.conversation_id = this.conversationId;
      if (note.trim()) payload.note = note.trim();
      const resp = await fetch(`/ui/browser/${encodeURIComponent(this.profile)}/hand-back`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (!resp.ok) {
        const text = await resp.text().catch(() => "");
        let msg = "";
        try {
          msg = JSON.parse(text)?.error?.message || "";
        } catch {
          msg = text.trim();
        }
        throw new Error(msg || "Could not hand back the browser.");
      }
      this.setDriving(false);
    } catch (err) {
      this.showError(err?.message || "Could not hand back the browser.");
    }
  }
}

if (!customElements.get("attache-novnc")) {
  customElements.define("attache-novnc", AttacheNoVNC);
}

function openConversationBrowserPanel() {
  const panel = document.getElementById("browser-panel");
  const toggle = document.querySelector("[data-browser-toggle]");
  if (!panel) return document.querySelector("attache-novnc");
  panel.hidden = false;
  if (toggle) toggle.setAttribute("aria-expanded", "true");
  const vnc = panel.querySelector("attache-novnc");
  vnc?.connect();
  return vnc;
}

function closeConversationBrowserPanel() {
  const panel = document.getElementById("browser-panel");
  const toggle = document.querySelector("[data-browser-toggle]");
  if (!panel) return;
  panel.hidden = true;
  if (toggle) toggle.setAttribute("aria-expanded", "false");
  panel.querySelector("attache-novnc")?.disconnect();
}

document.addEventListener("click", async (e) => {
  const toggleBtn = e.target.closest("[data-browser-toggle]");
  if (toggleBtn) {
    const panel = document.getElementById("browser-panel");
    if (!panel) return;
    if (panel.hidden) openConversationBrowserPanel();
    else closeConversationBrowserPanel();
    return;
  }

  const closeBtn = e.target.closest("[data-browser-close]");
  if (closeBtn) {
    closeConversationBrowserPanel();
    return;
  }

  const driveBtn = e.target.closest("[data-browser-drive]");
  if (driveBtn) {
    e.preventDefault();
    driveBtn.disabled = true;
    try {
      const vnc = openConversationBrowserPanel() || document.querySelector("attache-novnc");
      await vnc?.startDriving();
    } finally {
      driveBtn.disabled = false;
    }
  }
});

document.addEventListener("submit", async (e) => {
  const form = e.target.closest("form[data-browser-hand-back]");
  if (!form) return;
  e.preventDefault();
  const noteInput = form.querySelector('input[name="note"]');
  const submitBtn = form.querySelector('button[type="submit"]');
  if (submitBtn) submitBtn.disabled = true;
  try {
    const vnc = form.closest(".browser-panel, .browser-page")?.querySelector("attache-novnc") || document.querySelector("attache-novnc");
    await vnc?.handBack(noteInput?.value || "");
    if (noteInput) noteInput.value = "";
  } finally {
    if (submitBtn) submitBtn.disabled = false;
  }
});

document.addEventListener("htmx:after:swap", () => {
  const controls = document.getElementById("browser-status-controls");
  const vnc = controls?.closest(".browser-panel, .browser-page")?.querySelector("attache-novnc");
  if (!controls || !vnc) return;
  vnc.setDriving(controls.dataset.selfDriving === "true");
});
