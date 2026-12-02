import { defineConfig, devices } from '@playwright/test';

const port = Number(process.env.LIVE_BACKEND_PORT || 19090);
const baseURL = `http://127.0.0.1:${port}`;

export default defineConfig({
  testDir: './tests/e2e',
  testMatch: ['**/live-backend.spec.ts'],
  timeout: 60_000,
  expect: {
    timeout: 15_000,
  },
  fullyParallel: false,
  workers: 1,
  reporter: process.env.CI ? [['list'], ['html', { open: 'never' }]] : 'list',
  webServer: {
    command: 'node scripts/live-backend-harness.mjs',
    url: `${baseURL}/health`,
    reuseExistingServer: false,
    timeout: 30_000,
  },
  use: {
    baseURL,
    trace: 'retain-on-failure',
  },
  projects: [
    {
      name: 'live-backend',
      use: { ...devices['Desktop Chrome'] },
    },
  ],
});
