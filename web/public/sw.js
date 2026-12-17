// Service worker: caches the static build output only. It never touches the
// API (/console/v1, /v1), the JMAP proxy (/jmap) or any non-GET request, so
// no API response or mail is ever stored on the device.
const CACHE = 'concord-static-v1'
const STATIC_PREFIXES = ['/_next/static/', '/icons/']
const NEVER_CACHE_PREFIXES = ['/console/', '/v1/', '/jmap/', '/oauth/', '/.well-known/']

self.addEventListener('install', () => {
  void self.skipWaiting()
})

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches
      .keys()
      .then((names) => Promise.all(names.filter((name) => name !== CACHE).map((name) => caches.delete(name))))
      .then(() => self.clients.claim()),
  )
})

self.addEventListener('fetch', (event) => {
  const request = event.request
  if (request.method !== 'GET') return
  const url = new URL(request.url)
  if (url.origin !== self.location.origin) return
  if (NEVER_CACHE_PREFIXES.some((prefix) => url.pathname.startsWith(prefix))) return
  if (!STATIC_PREFIXES.some((prefix) => url.pathname.startsWith(prefix))) return
  event.respondWith(
    caches.open(CACHE).then(async (cache) => {
      const hit = await cache.match(request)
      if (hit) return hit
      const response = await fetch(request)
      if (response.ok) await cache.put(request, response.clone())
      return response
    }),
  )
})
