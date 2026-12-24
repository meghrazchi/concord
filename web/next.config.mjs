import { PHASE_DEVELOPMENT_SERVER } from 'next/constants.js'

// ADR-007 addendum: the console is a static export. Nothing here needs a Node
// server in production: no middleware, no server actions, no API routes, no
// image optimizer, no rewrites. In development, scripts/dev-server.mjs proxies
// the API paths so the browser sees one origin, as the edge presents it.
export default (phase) => ({
  ...(phase === PHASE_DEVELOPMENT_SERVER ? {} : { output: 'export' }),
  trailingSlash: true,
  images: { unoptimized: true },
  reactStrictMode: true,
  productionBrowserSourceMaps: false,
  webpack: (config, { dev, isServer }) => {
    // The modules every page uses are far below webpack's size threshold for
    // a shared chunk, so the App Router copies them into each route's chunk and
    // the overview downloads them twice. One named chunk carries them once.
    if (!dev && !isServer) {
      config.optimization.splitChunks.cacheGroups.consoleShared = {
        name: 'console-shared',
        test: /[\\/]src[\\/](lib[\\/](api|use-resource|format)|components[\\/]ui)\./,
        chunks: 'all',
        enforce: true,
        priority: 40,
      }
    }
    return config
  },
})
