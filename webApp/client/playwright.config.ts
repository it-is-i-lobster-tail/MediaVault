import { defineConfig, devices } from '@playwright/test';
import { createHash, X509Certificate } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

// Run through `make console-e2e` (webApp/client/e2e/run.sh), which brings up an
// isolated compose stack and exports these variables.
const out = process.env.NEPTONE_DEV_OUT ?? join(import.meta.dirname, '.e2e', 'stack');
const port = process.env.NEPTONE_CONSOLE_PORT ?? '28445';

/**
 * Trust for the private console CA, scoped to that one key: Chromium accepts
 * a chain only when it contains a certificate with this SPKI. Verification
 * stays on for everything else (no ignoreHTTPSErrors).
 */
export function consoleCASPKI(): string {
  const ca = new X509Certificate(readFileSync(join(out, 'console', 'ca.pem')));
  return createHash('sha256').update(ca.publicKey.export({ type: 'spki', format: 'der' })).digest('base64');
}

export default defineConfig({
  testDir: './e2e',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 60_000,
  reporter: [['list'], ['json', { outputFile: `test-results/results-${process.env.CONSOLE_E2E_IDLE_SECONDS ? 'expiry' : 'main'}.json` }]],
  use: {
    baseURL: `https://localhost:${port}`,
    ignoreHTTPSErrors: false,
    trace: 'retain-on-failure',
    launchOptions: { args: [`--ignore-certificate-errors-spki-list=${consoleCASPKI()}`] },
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'], ignoreHTTPSErrors: false } }],
});
