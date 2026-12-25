// Runs after `next build`. It never changes what the app does; it hardens the
// static output and writes the HTTP headers the static server must send:
//
//  1. Adds a Subresource Integrity hash to every same-origin script and
//     stylesheet tag of the exported pages.
//  2. Hashes every inline <script> of the exported pages and builds the
//     Content-Security-Policy header value from them (no 'unsafe-inline', no
//     'unsafe-eval'; Trusted Types required for scripts).
//  3. Writes csp/ (not served, not committed): the header values, a JSON map
//     the end-to-end server reads, and an nginx snippet.
import { createHash } from 'node:crypto'
import { mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from 'node:fs'
import { join, relative } from 'node:path'

const outDir = new URL('../out/', import.meta.url).pathname
const headersDir = new URL('../csp/', import.meta.url).pathname

// Pages that are not the console: the message viewer has its own policy.
const viewerPage = 'message-viewer.html'

function htmlFiles(dir) {
  const files = []
  for (const name of readdirSync(dir)) {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) files.push(...htmlFiles(path))
    else if (name.endsWith('.html')) files.push(path)
  }
  return files
}

const digest = (data, algorithm) => createHash(algorithm).update(data).digest('base64')
const inlineScriptHashes = new Set()
let integrityCount = 0

function integrityOf(url) {
  const path = join(outDir, url.split('?')[0])
  return `sha384-${digest(readFileSync(path), 'sha384')}`
}

for (const file of htmlFiles(outDir)) {
  const relativePath = relative(outDir, file)
  if (relativePath === viewerPage) continue
  let html = readFileSync(file, 'utf8')
  html = html.replace(/<script\b([^>]*?)\bsrc="(\/[^"]+)"([^>]*)>/g, (tag, before, src, after) => {
    if (tag.includes('integrity=')) return tag
    integrityCount += 1
    return `<script${before}src="${src}" integrity="${integrityOf(src)}"${after}>`
  })
  html = html.replace(
    /<link\b([^>]*?)\bhref="(\/_next\/static\/[^"]+\.(?:js|css))"([^>]*)>/g,
    (tag, before, href, after) => {
      if (tag.includes('integrity=')) return tag
      integrityCount += 1
      return `<link${before}href="${href}" integrity="${integrityOf(href)}"${after}>`
    },
  )
  writeFileSync(file, html)
  for (const match of html.matchAll(/<script\b(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/g)) {
    inlineScriptHashes.add(`'sha256-${digest(match[1], 'sha256')}'`)
  }
}

const consolePolicy = [
  "default-src 'none'",
  `script-src 'self' ${[...inlineScriptHashes].sort().join(' ')}`,
  "style-src 'self'",
  "img-src 'self' data:",
  "font-src 'self'",
  "connect-src 'self'",
  "manifest-src 'self'",
  "worker-src 'self'",
  "frame-src 'self'",
  "form-action 'self'",
  "base-uri 'none'",
  "object-src 'none'",
  "frame-ancestors 'none'",
  "require-trusted-types-for 'script'",
  'trusted-types nextjs#bundler concord-sw',
  'upgrade-insecure-requests',
].join('; ')

// The viewer shows untrusted mail inside a sandboxed iframe. Keep the policy of
// the <meta> tag in public/message-viewer.html and add frame-ancestors, which a
// meta tag cannot carry.
const viewerHtml = readFileSync(join(outDir, viewerPage), 'utf8')
const viewerMeta = /http-equiv="Content-Security-Policy"\s+content="([^"]+)"/.exec(viewerHtml)?.[1]
// eslint-disable-next-line no-restricted-syntax -- a build script, not the console
if (!viewerMeta) throw new Error('message-viewer.html has no Content-Security-Policy meta tag')
const viewerPolicy = `${viewerMeta}; frame-ancestors 'self'`

const commonHeaders = {
  'X-Content-Type-Options': 'nosniff',
  'Referrer-Policy': 'no-referrer',
  'Cross-Origin-Opener-Policy': 'same-origin',
  'Cross-Origin-Resource-Policy': 'same-origin',
  'Permissions-Policy':
    'publickey-credentials-get=(self), publickey-credentials-create=(self), camera=(), microphone=(), geolocation=(), payment=(), usb=()',
}
const headers = {
  console: {
    ...commonHeaders,
    'Content-Security-Policy': consolePolicy,
    'X-Frame-Options': 'DENY',
  },
  // The sandboxed viewer has an opaque origin, so its own script is a
  // cross-origin load from the browser's point of view.
  viewerScript: {
    'X-Content-Type-Options': 'nosniff',
    'Cross-Origin-Resource-Policy': 'cross-origin',
  },
  viewer: {
    ...commonHeaders,
    'Content-Security-Policy': viewerPolicy,
    'X-Frame-Options': 'SAMEORIGIN',
    'Cross-Origin-Resource-Policy': 'same-origin',
  },
}

mkdirSync(headersDir, { recursive: true })
writeFileSync(join(headersDir, 'content-security-policy.txt'), `${consolePolicy}\n`)
writeFileSync(join(headersDir, 'viewer-content-security-policy.txt'), `${viewerPolicy}\n`)
writeFileSync(join(headersDir, 'headers.json'), `${JSON.stringify(headers, null, 2)}\n`)

const addHeaders = (set) =>
  Object.entries(set)
    .map(([name, value]) => `    add_header ${name} "${value.replaceAll('"', '\\"')}" always;`)
    .join('\n')
writeFileSync(
  join(headersDir, 'nginx-headers.conf'),
  `# Generated by web/scripts/postbuild.mjs. Included in the server block that serves out/.
# Hashes cover the inline scripts of this exact build: rebuild, then redeploy both together.
location = /message-viewer.html {
${addHeaders(headers.viewer)}
    add_header Cache-Control "no-cache" always;
}
location = /message-viewer.js {
${addHeaders(headers.viewerScript)}
    add_header Cache-Control "no-cache" always;
}
location ~ \\.txt$ {
    default_type text/x-component;
${addHeaders(headers.console)}
    add_header Cache-Control "no-cache" always;
}
location /_next/static/ {
${addHeaders(headers.console)}
    add_header Cache-Control "public, max-age=31536000, immutable" always;
}
location / {
${addHeaders(headers.console)}
    add_header Cache-Control "no-cache" always;
    try_files $uri $uri/index.html =404;
}
`,
)
console.log(
  `postbuild: ${String(integrityCount)} integrity attributes, ${String(inlineScriptHashes.size)} inline script hashes, CSP ${String(consolePolicy.length)} bytes`,
)
