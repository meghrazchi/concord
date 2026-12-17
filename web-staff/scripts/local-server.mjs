// Runs the built staff console locally (docs/DEVELOPMENT.md): it serves out/
// with the generated headers and stands in for the Zero Trust proxy in front of
// `concord-api --role=admin`. Every /admin/v1 request is forwarded with the
// staff subject and the ingress secret the proxy would add; the browser sees one
// origin, like production. Local development only: it has no authentication of
// its own and trusts whoever can reach its port, so it listens on loopback.
//
//   CONCORD_ADMIN_API_URL           where concord-api --role=admin listens (default http://localhost:8080)
//   CONCORD_ADMIN_INGRESS_TOKEN     the ingress secret (required)
//   CONCORD_ADMIN_DEV_SUBJECT       the roster subject to act as (required, for example ada@corp.test)
//   CONCORD_ADMIN_SUBJECT_HEADER, CONCORD_ADMIN_INGRESS_HEADER   header names, when changed from the defaults
//   PORT                            default 5174; set CONCORD_ADMIN_ORIGIN of the API to http://localhost:<PORT>
import { createServer, request } from 'node:http'
import { existsSync, readFileSync, statSync } from 'node:fs'
import { extname, join, normalize } from 'node:path'

const root = new URL('..', import.meta.url).pathname
const outDir = join(root, 'out')
const port = Number(process.env.PORT ?? 5174)
const apiUrl = new URL(process.env.CONCORD_ADMIN_API_URL ?? 'http://localhost:8080')
const subject = process.env.CONCORD_ADMIN_DEV_SUBJECT
const ingressToken = process.env.CONCORD_ADMIN_INGRESS_TOKEN
const subjectHeader = process.env.CONCORD_ADMIN_SUBJECT_HEADER ?? 'X-Concord-Staff-Subject'
const ingressHeader = process.env.CONCORD_ADMIN_INGRESS_HEADER ?? 'X-Concord-Ingress-Token'

if (!subject || !ingressToken) {
  console.error(
    'Set CONCORD_ADMIN_DEV_SUBJECT and CONCORD_ADMIN_INGRESS_TOKEN (see docs/DEVELOPMENT.md).',
  )
  process.exit(1)
}
if (!existsSync(join(outDir, 'index.html'))) {
  console.error('Run `pnpm build` first: out/ does not exist.')
  process.exit(1)
}
const headers = JSON.parse(readFileSync(join(root, 'csp/headers.json'), 'utf8')).console

const types = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.ico': 'image/x-icon',
  '.txt': 'text/x-component',
  '.json': 'application/json',
}

function proxy(req, res) {
  const forwarded = { ...req.headers, host: apiUrl.host }
  forwarded[subjectHeader.toLowerCase()] = subject
  forwarded[ingressHeader.toLowerCase()] = ingressToken
  const upstream = request(
    {
      hostname: apiUrl.hostname,
      port: apiUrl.port,
      path: req.url,
      method: req.method,
      headers: forwarded,
    },
    (answer) => {
      res.writeHead(answer.statusCode ?? 502, answer.headers)
      answer.pipe(res)
    },
  )
  upstream.on('error', () => {
    res.writeHead(502, { 'Content-Type': 'text/plain' })
    res.end('concord-api --role=admin is not reachable')
  })
  req.pipe(upstream)
}

function serveStatic(res, pathname) {
  let file = normalize(join(outDir, decodeURIComponent(pathname)))
  if (!file.startsWith(outDir)) {
    res.writeHead(400)
    return res.end()
  }
  if (existsSync(file) && statSync(file).isDirectory()) file = join(file, 'index.html')
  res.statusCode = existsSync(file) ? 200 : 404
  if (res.statusCode === 404) file = join(outDir, '404.html')
  for (const [name, value] of Object.entries(headers)) res.setHeader(name, value)
  res.setHeader('Content-Type', types[extname(file)] ?? 'application/octet-stream')
  res.setHeader('Cache-Control', 'no-cache')
  res.end(readFileSync(file))
}

createServer((req, res) => {
  const { pathname } = new URL(req.url, 'http://localhost')
  if (pathname.startsWith('/admin/v1/')) return proxy(req, res)
  serveStatic(res, pathname)
}).listen(port, '127.0.0.1', () => {
  console.log(`staff console on http://localhost:${String(port)} acting as ${subject}`)
})
