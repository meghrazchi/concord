// `pnpm dev`: the Next.js development server with concord-api behind the same
// origin, as the edge presents them in production (docs/DEVELOPMENT.md).
// Development only; it listens on loopback.
//
//   CONCORD_API_URL   where concord-api listens (default http://localhost:8080)
//   PORT              default 5173; CONCORD_CONSOLE_ORIGIN (API) and
//                     CONCORD_CONSOLE_URL (core) must be http://localhost:<PORT>
import { createServer } from 'node:http'
import { fileURLToPath } from 'node:url'
import next from 'next'
import { isApiPath, proxyToApi } from './dev-proxy.mjs'

const port = Number(process.env.PORT ?? 5173)
const apiUrl = new URL(process.env.CONCORD_API_URL ?? 'http://localhost:8080')

const server = createServer()
const app = next({
  dev: true,
  dir: fileURLToPath(new URL('..', import.meta.url)),
  hostname: 'localhost',
  port,
  httpServer: server, // carries the hot-reload WebSocket
})
await app.prepare()
const handlePage = app.getRequestHandler()

server.on('request', (incoming, response) => {
  const { pathname } = new URL(incoming.url, 'http://localhost')
  if (isApiPath(pathname)) return proxyToApi(apiUrl, incoming, response)
  void handlePage(incoming, response)
})
server.listen(port, 'localhost', () => {
  console.log(`console on http://localhost:${String(port)}, API at ${apiUrl.origin}`)
})
