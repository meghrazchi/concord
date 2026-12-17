// ADR-007 addendum: the staff console is a static export, like the customer
// console, and a separate app so its code never ships in the customer bundle
// and it is never served from the customer console's origin. Nothing here
// needs a Node server: no middleware, server actions, API routes, image
// optimizer or rewrites. Locally, scripts/local-server.mjs plays the Zero
// Trust proxy in front of concord-api --role=admin (docs/DEVELOPMENT.md).
export default {
  output: 'export',
  trailingSlash: true,
  images: { unoptimized: true },
  reactStrictMode: true,
  productionBrowserSourceMaps: false,
}
