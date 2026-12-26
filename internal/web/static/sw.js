const CACHE_NAME = "attache-offline-v1";
const OFFLINE_URL = "/static/offline.html";
const PRECACHE_URLS = [
  OFFLINE_URL,
  "/static/css/variables.css",
  "/static/css/app.css",
  "/static/icons/icon-192.png",
];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches
      .open(CACHE_NAME)
      .then((cache) => cache.addAll(PRECACHE_URLS))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) =>
        Promise.all(
          keys
            .filter((k) => k.startsWith("attache-offline-") && k !== CACHE_NAME)
            .map((k) => caches.delete(k))
        )
      )
      .then(() => self.clients.claim())
  );
});

self.addEventListener("fetch", (event) => {
  const req = event.request;
  if (req.method !== "GET") return;

  if (req.mode === "navigate") {
    event.respondWith(
      fetch(req).catch(() => caches.match(OFFLINE_URL))
    );
    return;
  }

  const url = new URL(req.url);
  if (url.origin === self.location.origin && PRECACHE_URLS.includes(url.pathname)) {
    event.respondWith(
      fetch(req).catch(() => caches.match(url.pathname))
    );
  }
});

self.addEventListener("push", (event) => {
  let payload = {};
  if (event.data) {
    try {
      payload = event.data.json();
    } catch {
      payload = { body: event.data.text() };
    }
  }

  const convId = payload.conversation_id || "";
  const tag = payload.tag || (convId ? `attache-conv-${convId}` : "attache-general");
  const url = payload.url || (convId ? `/c/${convId}` : "/");
  const sender = payload.sender || "Attaché";
  const convTitle = payload.conversation_title || "Attaché";
  const body = payload.body || "";

  event.waitUntil(
    self.registration.getNotifications({ tag }).then((existing) => {
      let count = 1;
      for (const n of existing) {
        if (n.data && typeof n.data.count === "number") {
          count = Math.max(count, n.data.count + 1);
        } else {
          count = Math.max(count, 2);
        }
      }

      let title = payload.title || `${sender} — ${convTitle}`;
      let displayBody = body;
      if (count > 1 && payload.kind !== "browser_help_request") {
        title = `${count} new messages in ${convTitle}`;
        displayBody = `${sender}: ${body}`;
      }

      return self.registration.showNotification(title, {
        body: displayBody,
        tag,
        renotify: true,
        icon: "/static/icons/icon-192.png",
        data: {
          url,
          conversation_id: convId,
          count,
        },
      });
    })
  );
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const targetPath = event.notification.data?.url || "/";
  const targetURL = new URL(targetPath, self.location.origin).href;

  event.waitUntil(
    self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((clients) => {
      for (const client of clients) {
        if (client.url === targetURL && "focus" in client) {
          return client.focus();
        }
      }
      for (const client of clients) {
        if (client.url.startsWith(self.location.origin) && "navigate" in client && "focus" in client) {
          return client.navigate(targetURL).then(() => client.focus());
        }
      }
      return self.clients.openWindow(targetURL);
    })
  );
});

self.addEventListener("message", (event) => {
  const data = event.data;
  if (!data || data.type !== "clear_notifications") return;

  const ids = new Set();
  if (typeof data.conversation_id === "string" && data.conversation_id) {
    ids.add(data.conversation_id);
  }
  if (Array.isArray(data.conversation_ids)) {
    for (const id of data.conversation_ids) {
      if (typeof id === "string" && id) ids.add(id);
    }
  }
  if (ids.size === 0) return;

  event.waitUntil(
    self.registration.getNotifications().then((notifications) => {
      for (const n of notifications) {
        const cid = n.data?.conversation_id || "";
        const tagMatch = typeof n.tag === "string" && n.tag.startsWith("attache-conv-")
          ? n.tag.slice("attache-conv-".length)
          : "";
        if (ids.has(cid) || ids.has(tagMatch)) {
          n.close();
        }
      }
    })
  );
});
