import { PHASE_DEVELOPMENT_SERVER } from 'next/constants.js'

// ADR-007 addendum: the console is a static export. Nothing here needs a Node
// server in production: no middleware, no server actions, no API routes, no
// image optimizer, no rewrites. In development only, `next dev` proxies the
// API paths to a local concord-api so the browser sees one origin, exactly as
// the edge presents it in production (the session cookie is `__Host-` and the
// API sends no CORS headers).
export default (phase) => {
  const isDevelopment = phase === PHASE_DEVELOPMENT_SERVER
  const apiUrl = process.env.CONCORD_API_URL ?? 'http://localhost:8080'
  return {
    ...(isDevelopment ? {} : { output: 'export' }),
    trailingSlash: true,
    images: { unoptimized: true },
    reactStrictMode: true,
    productionBrowserSourceMaps: false,
    ...(isDevelopment
      ? {
          async rewrites() {
            return ['/console/v1', '/v1', '/jmap'].map((prefix) => ({
              source: `${prefix}/:path*`,
              destination: `${apiUrl}${prefix}/:path*`,
            }))
          },
        }
      : {}),
  }
}
