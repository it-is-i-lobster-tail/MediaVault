import { expect, test } from '@playwright/test';
import { signIn } from './helpers';

// Runs only against a console started with a short idle timeout
// (run.sh sets NEPTONE_CONSOLE_IDLE_TIMEOUT=20s for this step).
const idle = Number(process.env.CONSOLE_E2E_IDLE_SECONDS ?? 0);

test('@expiry an idle session expires server-side and the app returns to sign-in', async ({ page }) => {
  test.skip(!idle, 'needs CONSOLE_E2E_IDLE_SECONDS (run via make console-e2e)');
  test.setTimeout((idle + 40) * 1000);
  await signIn(page);
  const info = (await (await page.request.get('/auth/session')).json()) as { idle_timeout_seconds: number };
  expect(info.idle_timeout_seconds).toBe(idle);
  // Activity before the deadline keeps it alive...
  await page.waitForTimeout((idle / 2) * 1000);
  expect((await page.request.get('/api/admin/status')).status()).toBe(200);
  // ...idleness past it ends it, even though the browser still has the cookie.
  await page.waitForTimeout((idle + 3) * 1000);
  expect((await page.request.get('/auth/session')).status()).toBe(401);
  await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Accounts' }).click();
  await expect(page.getByLabel('Bootstrap secret')).toBeVisible();
  await expect(page.getByText('Your session ended. Sign in again.')).toBeVisible();
});
