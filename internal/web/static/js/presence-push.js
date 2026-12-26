const PUSH_SUB_KEY = "attache_push_subscription_id";
const banner = document.getElementById("reconnect-banner");
let activeStreamId = "";
let swRegistrationPromise = null;

function activeConversationId() {
  return document.querySelector(".workspace")?.dataset.conversationId ?? "";
}

function storedPushSubId() {
  try {
    return localStorage.getItem(PUSH_SUB_KEY) ?? "";
  } catch {
    return "";
  }
}

function savePushSubId(id) {
  try {
    if (id) localStorage.setItem(PUSH_SUB_KEY, id);
    else localStorage.removeItem(PUSH_SUB_KEY);
  } catch {
    // Storage unavailable in private mode.
  }
}

function registerServiceWorker() {
  if (!("serviceWorker" in navigator)) return null;
  if (!swRegistrationPromise) {
    swRegistrationPromise = navigator.serviceWorker.register("/sw.js", { scope: "/" }).catch(() => null);
  }
  return swRegistrationPromise;
}

function attachPushSubToSSE() {
  const ws = document.querySelector(".workspace[hx-sse\\:connect]");
  const subId = storedPushSubId();
  if (!ws || !subId) return;
  const raw = ws.getAttribute("hx-sse:connect");
  if (!raw || raw.includes("push_subscription_id=")) return;
  const sep = raw.includes("?") ? "&" : "?";
  ws.setAttribute("hx-sse:connect", `${raw}${sep}push_subscription_id=${encodeURIComponent(subId)}`);
}

function clearReadNotifications() {
  if (!("serviceWorker" in navigator)) return;
  const ids = new Set();
  const active = activeConversationId();
  if (active) ids.add(active);
  for (const li of document.querySelectorAll("#sidebar-list li[data-conversation-id][data-unread='0']")) {
    if (li.dataset.conversationId) ids.add(li.dataset.conversationId);
  }
  if (ids.size === 0) return;

  const msg = { type: "clear_notifications", conversation_ids: Array.from(ids) };
  if (navigator.serviceWorker.controller) {
    navigator.serviceWorker.controller.postMessage(msg);
    return;
  }
  navigator.serviceWorker.ready
    .then((reg) => reg?.active?.postMessage(msg))
    .catch(() => {});
}

function sendPresence(visible) {
  if (!activeStreamId) return;
  const payload = {
    stream_id: activeStreamId,
    conversation_id: activeConversationId(),
    visible: Boolean(visible),
    push_subscription_id: storedPushSubId(),
  };
  fetch("/ui/presence", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
    keepalive: true,
  }).catch(() => {});
}

function handleConnectedPayload(raw) {
  if (!raw) return;
  try {
    const parsed = JSON.parse(raw);
    if (parsed && parsed.stream_id) {
      activeStreamId = parsed.stream_id;
      sendPresence(!document.hidden);
    }
  } catch {
    // Ignore malformed payload.
  }
}

function urlBase64ToUint8Array(base64String) {
  const pad = "=".repeat((4 - (base64String.length % 4)) % 4);
  const b64 = (base64String + pad).replace(/-/g, "+").replace(/_/g, "/");
  const raw = atob(b64);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

function setPushStatus(text, variant = "") {
  const el = document.querySelector("[data-push-status]");
  if (!el) return;
  el.textContent = text;
  if (variant) el.dataset.variant = variant;
  else delete el.dataset.variant;
  el.hidden = !text;
}

function defaultDeviceLabel() {
  const ua = navigator.userAgent || "";
  if (/Android/i.test(ua)) return "Android";
  if (/iPhone|iPad|iPod/i.test(ua)) return "iPhone";
  if (/CrOS/i.test(ua)) return "Chromebook";
  if (/Windows/i.test(ua)) return "Windows";
  if (/Mac/i.test(ua)) return "Mac";
  if (/Linux/i.test(ua)) return "Linux";
  return "Browser";
}

function showIOSInstallHintIfNeeded() {
  const hint = document.querySelector("[data-ios-install-hint]");
  if (!hint) return;
  const isIOS = /iPhone|iPad|iPod/i.test(navigator.userAgent || "");
  const isStandalone = window.matchMedia?.("(display-mode: standalone)")?.matches || window.navigator.standalone === true;
  if (isIOS && !isStandalone) hint.hidden = false;
}

async function refreshPushSection() {
  if (window.htmx && typeof window.htmx.ajax === "function") {
    await window.htmx.ajax("GET", "/ui/push/subscriptions", { target: "#push-section", swap: "outerHTML" });
    showIOSInstallHintIfNeeded();
    return;
  }
  window.location.reload();
}

async function enableWebPush(btn) {
  if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) {
    setPushStatus("Web Push notifications are not supported in this browser.", "warning");
    return;
  }
  btn.disabled = true;
  try {
    const permission = await Notification.requestPermission();
    if (permission !== "granted") {
      setPushStatus("Notification permission was not granted.", "warning");
      return;
    }
    await registerServiceWorker();
    const reg = await navigator.serviceWorker.ready;
    const keyResp = await fetch("/api/v1/push/vapid-key");
    if (!keyResp.ok) throw new Error("Unable to fetch VAPID public key.");
    const { public_key: publicKey } = await keyResp.json();
    if (!publicKey) throw new Error("Server returned an empty VAPID public key.");

    let sub = await reg.pushManager.getSubscription();
    if (!sub) {
      sub = await reg.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: urlBase64ToUint8Array(publicKey),
      });
    }
    const subJSON = sub.toJSON();
    const labelInput = document.querySelector("[data-push-label]");
    const label = (labelInput?.value || "").trim() || defaultDeviceLabel();

    const saveResp = await fetch("/api/v1/push/subscriptions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        label,
        endpoint: sub.endpoint,
        p256dh: subJSON.keys?.p256dh || "",
        auth: subJSON.keys?.auth || "",
      }),
    });
    if (!saveResp.ok) throw new Error("Unable to save notification subscription.");
    const created = await saveResp.json();
    if (created?.id) savePushSubId(created.id);
    await refreshPushSection();
    setPushStatus("Notifications enabled on this device.", "success");
  } catch (err) {
    setPushStatus(err?.message || "Failed to enable notifications.", "danger");
  } finally {
    btn.disabled = false;
  }
}

async function removeWebPush(subId, btn) {
  btn.disabled = true;
  try {
    const resp = await fetch(`/api/v1/push/subscriptions/${encodeURIComponent(subId)}`, { method: "DELETE" });
    if (!resp.ok && resp.status !== 404) throw new Error("Unable to remove device.");
    if (storedPushSubId() === subId) {
      savePushSubId("");
      if ("serviceWorker" in navigator) {
        const reg = await navigator.serviceWorker.getRegistration("/");
        const cur = await reg?.pushManager?.getSubscription();
        await cur?.unsubscribe?.();
      }
    }
    await refreshPushSection();
  } catch (err) {
    setPushStatus(err?.message || "Failed to remove device.", "danger");
    btn.disabled = false;
  }
}

attachPushSubToSSE();
registerServiceWorker();
showIOSInstallHintIfNeeded();
clearReadNotifications();

document.addEventListener("connected", (e) => handleConnectedPayload(e.detail?.data));
document.addEventListener("htmx:sse:after:message", (e) => {
  if (e.detail?.message?.event === "connected") handleConnectedPayload(e.detail.message.data);
});
document.addEventListener("visibilitychange", () => {
  const visible = !document.hidden;
  sendPresence(visible);
  if (visible) clearReadNotifications();
});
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
  const enableBtn = e.target.closest("[data-push-enable]");
  if (enableBtn) {
    await enableWebPush(enableBtn);
    return;
  }

  const removeBtn = e.target.closest("[data-push-remove]");
  if (removeBtn) {
    e.preventDefault();
    await removeWebPush(removeBtn.dataset.pushRemove, removeBtn);
    return;
  }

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
    if (sidebar) sidebar.dataset.variant = sidebar.dataset.variant === "open" ? "" : "open";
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
    setTimeout(() => { copyBtn.textContent = prev; }, 1500);
  } catch {
    // Clipboard unavailable on insecure context.
  }
});
