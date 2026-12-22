// wacky-web service worker: caches only the static app shell and handles Web Push
// notifications. Never caches /api/* responses, /login, /logout, or session data.
"use strict";

const CACHE_NAME = "wackyweb-shell-__BUILD_HASH__";
const SHELL_PATHS = [
  "/",
  "/style.css",
  "/app.js",
  "/manifest.webmanifest",
  "/icons/icon-192.png",
  "/icons/icon-512.png",
  "/icons/icon-512-maskable.png",
  "/icons/apple-touch-icon.png",
];
const SHELL_SET = new Set(SHELL_PATHS);

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches
      .open(CACHE_NAME)
      .then((cache) =>
        Promise.all(
          SHELL_PATHS.map((path) =>
            fetch(new Request(path, { cache: "reload" })).then((res) => {
              if (!res.ok) {
                throw new Error("Failed to precache " + path + " (" + res.status + ")");
              }
              return cache.put(path, res);
            })
          )
        )
      )
      .then(() => self.skipWaiting())
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((keys) => Promise.all(keys.filter((k) => k !== CACHE_NAME).map((k) => caches.delete(k))))
      .then(() => self.clients.claim())
  );
});

self.addEventListener("fetch", (event) => {
  const req = event.request;
  if (req.method !== "GET") return;

  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;

  // Never cache API calls, auth endpoints, health probes, the service worker itself, or session data.
  if (
    url.pathname.startsWith("/api/") ||
    url.pathname === "/login" ||
    url.pathname === "/logout" ||
    url.pathname === "/healthz" ||
    url.pathname === "/sw.js"
  ) {
    return;
  }

  // Navigation requests: network first with offline fallback to cached app shell.
  if (req.mode === "navigate") {
    event.respondWith(
      fetch(req)
        .then((res) => {
          if (res.ok && (url.pathname === "/" || url.pathname === "/index.html")) {
            const copy = res.clone();
            caches.open(CACHE_NAME).then((c) => c.put("/", copy)).catch(() => {});
          }
          return res;
        })
        .catch(() => caches.match("/"))
    );
    return;
  }

  // Known app shell assets (including ?v=<hash> cache-busted requests): network first
  // with offline fallback so deploys take effect immediately instead of serving stale JS/CSS.
  const cacheKey = url.pathname === "/index.html" ? "/" : url.pathname;
  if (SHELL_SET.has(cacheKey)) {
    event.respondWith(
      fetch(req)
        .then((res) => {
          if (res.ok) {
            const copy = res.clone();
            caches.open(CACHE_NAME).then((c) => c.put(cacheKey, copy)).catch(() => {});
          }
          return res;
        })
        .catch(() => caches.match(cacheKey))
    );
  }
});

function safeLocalUrl(u) {
  return typeof u === "string" && u.startsWith("/") && !u.startsWith("//") && !u.startsWith("/\\") ? u : "/";
}

self.addEventListener("push", (event) => {
  let data = {};
  if (event.data) {
    try {
      data = event.data.json();
    } catch {
      data = { body: event.data.text() };
    }
  }
  const title = typeof data.title === "string" && data.title ? data.title : "wacky-web";
  const body = typeof data.body === "string" ? data.body : "";
  const agentId = typeof data.agentId === "string" ? data.agentId : "";
  const tag = typeof data.tag === "string" && data.tag ? data.tag : agentId ? "agent-" + agentId : "wacky-web";
  const targetUrl = safeLocalUrl(data.url);

  event.waitUntil(
    self.registration.showNotification(title, {
      body,
      tag,
      renotify: true,
      icon: "/icons/icon-192.png",
      badge: "/icons/icon-192.png",
      data: { agentId, url: targetUrl },
    })
  );
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const payload = (event.notification && event.notification.data) || {};
  const agentId = typeof payload.agentId === "string" ? payload.agentId : "";
  const targetUrl = safeLocalUrl(payload.url);

  event.waitUntil(
    self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((windowClients) => {
      for (const client of windowClients) {
        if (new URL(client.url).origin === self.location.origin) {
          if (agentId) {
            client.postMessage({ type: "open-agent", agentId });
          }
          if ("focus" in client) {
            return client.focus();
          }
          return undefined;
        }
      }
      if (self.clients.openWindow) {
        return self.clients.openWindow(targetUrl);
      }
      return undefined;
    })
  );
});
