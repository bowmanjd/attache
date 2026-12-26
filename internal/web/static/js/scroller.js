class AttacheScroller extends HTMLElement {
  connectedCallback() {
    this.pinned = true;
    this.loadingOlder = false;
    this.prevScrollHeight = 0;
    this.jumpBtn = this.querySelector(".jump-latest");

    this.addEventListener("scroll", () => this.onScroll(), { passive: true });
    this.addEventListener("htmx:before:swap", (e) => {
      if (e.target?.id === "history-loader") {
        this.prevScrollHeight = this.scrollHeight;
      }
    });
    this.addEventListener("htmx:after:swap", () => {
      if (this.prevScrollHeight > 0) {
        const delta = this.scrollHeight - this.prevScrollHeight;
        if (delta > 0) {
          this.scrollTop += delta;
        }
        this.prevScrollHeight = 0;
      }
      this.loadingOlder = false;
    });

    this.jumpBtn?.addEventListener("click", () => {
      this.pinned = true;
      this.scrollToBottom();
      this.updateButton();
    });

    this.observer = new MutationObserver(() => {
      if (this.pinned) {
        this.scrollToBottom();
      } else {
        this.updateButton();
      }
    });
    this.observer.observe(this, { childList: true, subtree: true, characterData: true });
    this.scrollToBottom();
  }

  disconnectedCallback() {
    this.observer?.disconnect();
  }

  onScroll() {
    const gap = this.scrollHeight - this.scrollTop - this.clientHeight;
    this.pinned = gap <= 24;
    this.updateButton();

    if (!this.loadingOlder && this.scrollTop <= 48) {
      const btn = this.querySelector("#history-loader button");
      if (btn && !btn.disabled) {
        this.loadingOlder = true;
        btn.click();
      }
    }
  }

  scrollToBottom() {
    this.scrollTop = this.scrollHeight;
  }

  updateButton() {
    if (this.jumpBtn) {
      this.jumpBtn.hidden = this.pinned;
    }
  }
}

customElements.define("attache-scroller", AttacheScroller);
