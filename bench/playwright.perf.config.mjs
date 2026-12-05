// Playwright config for bench/frontend-perf.sh.
//
// No webServer block on purpose: the benchmark stage starts one `vite preview`
// per ref so each measurement serves that ref's own build. Playwright's
// reuseExistingServer would happily measure whichever build happened to be
// serving already.
export default {
  testDir: process.env.PERF_TESTDIR,
  outputDir: process.env.PERF_OUTDIR,
  timeout: 90_000,
  fullyParallel: false,
  workers: 1,
  reporter: [['line']],
  expect: { timeout: 10_000 },
  use: {
    baseURL: process.env.PERF_BASEURL || 'http://127.0.0.1:4173',
    trace: 'off',
    video: 'off',
    screenshot: 'off'
  },
  projects: [
    {
      name: 'desktop',
      use: { browserName: 'chromium', viewport: { width: 1440, height: 900 } }
    },
    {
      name: 'mobile',
      use: {
        browserName: 'chromium',
        viewport: { width: 390, height: 844 },
        deviceScaleFactor: 2.625,
        isMobile: true,
        hasTouch: true,
        userAgent:
          'Mozilla/5.0 (Linux; Android 11; Pixel 5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36'
      }
    }
  ]
};
