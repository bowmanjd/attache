// Reads a message as it looks on the page, with list markers and without buttons.
function visibleText(body) {
  const copy = body.cloneNode(true);
  for (const el of copy.querySelectorAll(".codeblock > header")) el.remove();
  for (const li of copy.querySelectorAll("li")) {
    const list = li.parentElement;
    const number = list.matches("ol") ? list.start + [...list.children].indexOf(li) : 0;
    const target = li.firstElementChild?.matches("p") && !li.firstChild.textContent.trim() ? li.firstElementChild : li;
    target.prepend(number ? `${number}. ` : "- ");
  }
  // innerText only keeps line breaks of elements that are part of the page.
  copy.style.cssText = "position: fixed; inset-inline-start: -200vw; inline-size: 60rem";
  document.body.append(copy);
  const text = copy.innerText.trim();
  copy.remove();
  return text;
}

async function fetchMarkdown(url) {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`HTTP ${resp.status}`);
  return new Blob([(await resp.text()).trimEnd()], { type: "text/plain" });
}

function showResult(opener, mark, label) {
  opener.textContent = mark;
  opener.setAttribute("aria-label", label);
  setTimeout(() => {
    opener.textContent = "⋮";
    opener.setAttribute("aria-label", "Message actions");
  }, 1500);
}

document.addEventListener("click", async (e) => {
  const link = e.target.closest(".message menu a[download]");
  if (link) return link.closest("[popover]").hidePopover();

  const button = e.target.closest("button[data-copy-message]");
  if (!button) return;
  const message = button.closest(".message");
  const opener = message.querySelector("header > button[popovertarget]");
  try {
    if (button.dataset.copyMessage === "text") {
      await navigator.clipboard.writeText(visibleText(message.querySelector(".markdown")));
    } else {
      // Safari only allows copying if the clipboard call happens before the download ends.
      await navigator.clipboard.write([new ClipboardItem({ "text/plain": fetchMarkdown(button.dataset.url) })]);
    }
    showResult(opener, "✓", "Copied");
  } catch {
    showResult(opener, "✗", "Could not copy");
  }
});
