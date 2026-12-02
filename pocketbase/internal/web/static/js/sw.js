// GolfTrack service worker — caches static assets for offline play.
//
// Scope is '/' (granted by the Service-Worker-Allowed response header the
// /sw.js route sets), so it covers the entire app even though the file lives
// under /static/.
//
// Caching strategies:
//   /static/  — stale-while-revalidate; the asset URLs are not fingerprinted,
//               so every hit refreshes the cache in the background and the
//               next load picks up a redeployed stylesheet or script.
//   navigate  — network-first, fall back to the cached version of the page.
//   /api/     — always network; the page JS queues mutations when offline.

// Bump when this file changes how the cache is laid out. Changes to the cached
// assets themselves need no bump: /static/ is revalidated on every hit.
var CACHE = 'golftrack-v3';

// Assets pre-loaded on install so the round-play page renders immediately
// after the golfer's first online visit, even when signal disappears later.
var PRECACHE = [
  '/static/css/app.css',
  '/static/js/golftrack.js',
  '/static/js/alpine.min.js',
  '/static/js/round-play.js',
  '/static/manifest.webmanifest',
  '/static/icons/icon-192.png',
  '/static/icons/icon-512.png',
  '/static/icons/icon-512-maskable.png',
];

// cacheablePage keeps only a page the golfer actually got. A signed-out or
// expired session is redirected to the sign-in page, and caching that under
// the play page's URL would replace the round with a sign-in form offline.
function cacheablePage(res) {
  return !!res && res.ok && !res.redirected;
}

self.addEventListener('install', function (e) {
  e.waitUntil(
    caches.open(CACHE).then(function (cache) {
      return cache.addAll(PRECACHE);
    })
  );
  // Activate immediately rather than waiting for old tabs to close.
  self.skipWaiting();
});

self.addEventListener('activate', function (e) {
  // Delete caches from previous versions of the service worker.
  e.waitUntil(
    caches.keys().then(function (keys) {
      return Promise.all(
        keys.filter(function (k) { return k !== CACHE; }).map(function (k) {
          return caches.delete(k);
        })
      );
    })
  );
  self.clients.claim();
});

// Sign-out purges the cache: it holds authenticated, personalized HTML
// (including the round JSON embedded in the play page), and leaving it in
// place would let a subsequent signed-out or different user on this device
// open a previous golfer's cached round while offline.
self.addEventListener('message', function (e) {
  if (!e.data) return;

  if (e.data.type === 'clear-cache') {
    e.waitUntil(caches.delete(CACHE));
    return;
  }

  // The page that installed this worker was fetched before the worker
  // existed, so the fetch handler never saw it and its HTML is not cached.
  // golftrack.js asks for it explicitly once the worker is active, so the
  // very first offline reload after a golfer's first visit still renders.
  if (e.data.type === 'cache-page' && e.data.url) {
    e.waitUntil(
      fetch(new Request(e.data.url, { credentials: 'same-origin' })).then(function (res) {
        if (!cacheablePage(res)) return;
        return caches.open(CACHE).then(function (c) { return c.put(e.data.url, res); });
      }).catch(function () {
        // Offline again already, or the page is no longer available; the
        // fetch handler will cache it on the next successful navigation.
      })
    );
  }
});

self.addEventListener('fetch', function (e) {
  var req = e.request;
  var url = new URL(req.url);

  // Only intercept same-origin requests.
  if (url.origin !== self.location.origin) return;

  // API calls always go to the network; round-play.js handles failures.
  if (url.pathname.startsWith('/api/')) return;

  // Static assets: serve the cached copy for speed, but always revalidate in
  // the background. The URLs carry no fingerprint, so without this a deploy
  // that changes app.css or a script would leave existing clients on the old
  // copy forever; refreshing the cache on every hit means the next load gets
  // the new asset.
  if (url.pathname.startsWith('/static/') || url.pathname === '/sw.js') {
    e.respondWith(
      caches.match(req).then(function (cached) {
        var fetched = fetch(req).then(function (res) {
          if (res && res.ok) {
            var clone = res.clone();
            caches.open(CACHE).then(function (c) { c.put(req, clone); });
          }
          return res;
        });
        if (!cached) return fetched;
        e.waitUntil(fetched.catch(function () {}));
        return cached;
      })
    );
    return;
  }

  // HTML pages: try network, fall back to cached version so the play page
  // renders even without a connection.
  if (req.mode === 'navigate') {
    e.respondWith(
      fetch(req)
        .then(function (res) {
          if (cacheablePage(res)) {
            var clone = res.clone();
            caches.open(CACHE).then(function (c) { c.put(req, clone); });
          }
          return res;
        })
        .catch(function () {
          return caches.match(req);
        })
    );
  }
});
