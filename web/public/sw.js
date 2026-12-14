// The console's service worker (PLAN Goal AG). It intercepts nothing: it is
// there so that an upload handed to the browser's Background Fetch goes on
// after the console's tab is closed, as far as the browser offers it. What
// the upload is, and whether it is allowed, is the server's to say.
self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim());
});

// The browser shows its own line for a background fetch while it runs; when
// it is over, the line says how it ended.
self.addEventListener('backgroundfetchsuccess', (event) => {
  event.waitUntil(event.updateUI({ title: 'Uploaded to CactusFS' }));
});

self.addEventListener('backgroundfetchfail', (event) => {
  event.waitUntil(event.updateUI({ title: 'An upload to CactusFS did not finish' }));
});
