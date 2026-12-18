import { defineConfig, devices } from '@playwright/test';

// A preinstalled Chromium when MV_E2E_CHROMIUM names one (no download),
// else Playwright's own for its pinned version.
const executablePath = process.env.MV_E2E_CHROMIUM || undefined;

export default defineConfig({
  testDir: '.',
  testMatch: '*.spec.ts',
  globalSetup: './global-setup.ts',
  // One server for the whole run, and its sign-in rate limits are per
  // client address: tests run one at a time.
  workers: 1,
  fullyParallel: false,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: 'list',
  outputDir: `${process.env.TMPDIR ?? '/tmp'}/mediavault-webapp-e2e-results`,
  use: {
    trace: 'off',
    screenshot: 'off',
    video: 'off',
  },
  projects: [
    {
      name: 'chromium',
      use: {
        ...devices['Desktop Chrome'],
        headless: true,
        launchOptions: executablePath ? { executablePath, args: ['--no-sandbox'] } : {},
      },
    },
  ],
});
