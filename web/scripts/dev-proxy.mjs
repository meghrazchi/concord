// The API proxy of the development server (scripts/dev-server.mjs). Next.js
// rewrites cannot do this job: they always replace the Host header with the
// target's, and concord-api accepts the console session on /v1 only when Host
// is the console origin (docs/API.md, "The console session").
import { request } from 'node:http'

// The paths the edge sends to concord-api on the console host: the REST and
// console APIs, JMAP, and the OAuth authorization server (its issuer is the
// console origin).
const apiPrefixes = [
  '/console/v1',
  '/v1',
  '/jmap',
  '/oauth',
  '/.well-known/oauth-authorization-server',
]

export function isApiPath(pathname) {
  return apiPrefixes.some((prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`))
}

// proxyToApi forwards a request unchanged, the browser's Host included.
export function proxyToApi(apiUrl, incoming, response) {
  const upstream = request(
    {
      hostname: apiUrl.hostname,
      port: apiUrl.port,
      path: incoming.url,
      method: incoming.method,
      headers: incoming.headers,
    },
    (answer) => {
      response.writeHead(answer.statusCode ?? 502, answer.headers)
      answer.pipe(response)
    },
  )
  upstream.on('error', () => {
    if (response.headersSent) return response.destroy()
    response.writeHead(502, { 'Content-Type': 'text/plain' })
    response.end(`concord-api is not reachable at ${apiUrl.origin}`)
  })
  response.on('close', () => upstream.destroy())
  incoming.pipe(upstream)
}
