// maquinista-ui service worker — installability leg of the PWA (brisar-style).
//
// Deliberately NO fetch handler: every request — including the router's SSE
// streams — bypasses the worker entirely and hits the network directly, so
// streaming behavior is byte-for-byte identical to the pre-PWA app. The
// worker exists so the browser treats the dashboard as installable and so a
// future push/offline leg has a place to land (see brisar ADR-0088 for the
// push shape this mirrors).
self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});
