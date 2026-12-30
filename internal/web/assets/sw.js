// Zero-dependency PWA Service Worker for uta Web Control Plane.
// Caches static shell assets for offline boot and scaffolds Web Push notifications.
// Never caches /api/*, /preview/*, /mcp, or /.well-known/* responses.

const CACHE_NAME = 'uta-cockpit-shell-v1';

const SHELL_ASSETS = [
  '/',
  '/index.html',
  '/manifest.webmanifest',
  '/assets/mark.svg',
  '/css/tokens.css',
  '/css/layout.css',
  '/css/components.css',
  '/js/app.js',
  '/js/api.js',
  '/js/ui.js',
  '/js/palette.js',
  '/js/snapshot.js',
  '/js/terminal.js',
  '/js/views/overview.js',
  '/js/views/sessions.js',
  '/js/views/approvals.js',
  '/js/views/cost.js',
  '/js/views/memory.js',
  '/js/views/ledger.js',
  '/js/views/modes.js',
  '/js/views/providers.js',
  '/js/views/protocols.js',
  '/js/views/worktrees.js',
  '/js/views/board.js',
  '/js/views/newrun.js',
  '/fonts/fraunces-latin.woff2',
  '/fonts/geist-latin.woff2',
  '/fonts/ibm-plex-mono-400.woff2',
  '/fonts/ibm-plex-mono-500.woff2',
  '/fonts/ibm-plex-mono-600.woff2',
];

function isBypassPath(pathname) {
  return pathname.startsWith('/api/') ||
    pathname.startsWith('/preview/') ||
    pathname === '/mcp' ||
    pathname.startsWith('/.well-known/');
}

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(CACHE_NAME)
      .then((cache) => cache.addAll(SHELL_ASSETS).catch(() => null))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys()
      .then((keys) => Promise.all(
        keys.filter((k) => k !== CACHE_NAME).map((k) => caches.delete(k))
      ))
      .then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;

  let url;
  try {
    url = new URL(req.url);
  } catch {
    return;
  }
  if (url.origin !== self.location.origin) return;
  if (isBypassPath(url.pathname)) return;

  // Navigation requests: network-first with cached shell fallback for offline startup.
  if (req.mode === 'navigate' || url.pathname === '/' || url.pathname === '/index.html') {
    event.respondWith(
      fetch(req)
        .then((resp) => {
          if (resp && resp.ok) {
            const copy = resp.clone();
            caches.open(CACHE_NAME).then((cache) => cache.put('/', copy)).catch(() => null);
          }
          return resp;
        })
        .catch(() => caches.match('/') || caches.match('/index.html'))
    );
    return;
  }

  // Static shell assets: cache-first with background refresh.
  event.respondWith(
    caches.match(req).then((cached) => {
      const networkFetch = fetch(req).then((resp) => {
        if (resp && resp.ok) {
          const copy = resp.clone();
          caches.open(CACHE_NAME).then((cache) => cache.put(req, copy)).catch(() => null);
        }
        return resp;
      }).catch(() => cached);
      return cached || networkFetch;
    })
  );
});

// Web Push notification scaffold (triggered by paired push relay when enabled).
self.addEventListener('push', (event) => {
  let payload = { title: 'uta · Control Plane', body: 'New agent update available', route: '/#/board' };
  if (event.data) {
    try {
      const parsed = event.data.json();
      if (parsed && typeof parsed === 'object') {
        payload = {
          title: String(parsed.title || payload.title),
          body: String(parsed.body || payload.body),
          route: String(parsed.route || payload.route),
          tag: parsed.tag ? String(parsed.tag) : 'uta-push',
        };
      }
    } catch {
      const txt = event.data.text();
      if (txt) payload.body = txt;
    }
  }
  event.waitUntil(
    self.registration.showNotification(payload.title, {
      body: payload.body,
      icon: '/assets/mark.svg',
      badge: '/assets/mark.svg',
      tag: payload.tag || 'uta-push',
      data: { route: payload.route || '/#/board' },
    })
  );
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const targetRoute = (event.notification && event.notification.data && event.notification.data.route) || '/#/board';
  event.waitUntil(
    self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then((clients) => {
      for (const client of clients) {
        if (client.url && client.url.startsWith(self.location.origin) && 'focus' in client) {
          client.navigate(targetRoute).catch(() => null);
          return client.focus();
        }
      }
      if (self.clients.openWindow) {
        return self.clients.openWindow(targetRoute);
      }
      return null;
    })
  );
});
