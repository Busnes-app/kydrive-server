import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './browser',
  testMatch: '*.spec.mjs',
  globalSetup: './browser/setup.mjs',
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,
  timeout: 45000,
  use: { baseURL: 'http://127.0.0.1:5391', trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  projects: ['light', 'dark'].flatMap(colorScheme => [390, 1280].map(width => ({
    name: `${colorScheme}-${width}`,
    use: { browserName: 'chromium', colorScheme, viewport: { width, height: 900 } },
  }))),
  webServer: (process.env.KY_BRAND_ONLY === '1'
    ? [[5391, '']]
    : [[5391, ''], [5392, '--sso'], [5393, '--legacy-sso'], [5394, '--vault']]
  ).map(([port, mode]) => ({
    command: `node browser/server.mjs ${mode}`,
    url: `http://127.0.0.1:${port}`,
    reuseExistingServer: false,
    gracefulShutdown: { signal: 'SIGTERM', timeout: 10000 },
  })),
});
