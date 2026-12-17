import { defineConfig, devices } from '@playwright/test'

// The end-to-end tests run the static export against a fake staff origin
// (e2e/mock-server.mjs): one origin that serves out/ with the generated CSP
// and answers the APIs, exactly as the edge presents them.
export default defineConfig({
  testDir: './e2e',
  testMatch: '**/*.spec.ts',
  fullyParallel: false,
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  reporter: process.env.CI ? [['github'], ['html', { open: 'never' }]] : 'list',
  use: { baseURL: 'http://localhost:4273', trace: 'retain-on-failure' },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: {
    command: 'PORT=4273 node e2e/mock-server.mjs',
    url: 'http://localhost:4273/',
    reuseExistingServer: false,
    timeout: 30_000,
  },
})
