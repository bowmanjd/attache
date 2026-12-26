class AttacheScroller extends HTMLElement {
  connectedCallback() {
    this.pinned = true;
    this.jumpBtn = this.querySelector(".jump-latest");

    this.addEventListener("scroll", () => this.onScroll(), { passive: true });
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
