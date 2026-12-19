import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { defineConfig, devices } from '@playwright/test';

// One temporary directory holds everything a run makes (server, relay,
// Playwright's results). The workers load this file again and inherit the
// variable, so they agree on it; only the process that made it removes it,
// on exit, after Playwright's last write there.
if (!process.env.MV_E2E_DIR) {
  const made = mkdtempSync(join(tmpdir(), 'mediavault-webapp-e2e-'));
  process.env.MV_E2E_DIR = made;
  // On a signal the directory still goes, and the process still dies of
  // that signal. When something else listens (global-setup.ts, Playwright)
  // it ends the run and the signal is raised again on exit, after
  // Playwright's last write; when nothing does, the default action would
  // skip 'exit', so it happens here.
  let signalled: NodeJS.Signals | undefined;
  const remove = () => rmSync(made, { recursive: true, force: true });
  process.on('exit', () => {
    remove();
    if (signalled) process.kill(process.pid, signalled);
  });
  for (const s of ['SIGINT', 'SIGTERM'] as const) {
    process.once(s, () => {
      signalled = s;
      if (process.listenerCount(s) === 0) process.exit();
    });
  }
}
const dir = process.env.MV_E2E_DIR;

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
  outputDir: join(dir, 'results'),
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
