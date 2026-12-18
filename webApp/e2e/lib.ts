import { readFileSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import { test as base, expect, type Page } from '@playwright/test';

/** The first admin, made by `mediavault user create --admin --email`. */
export const ADMIN_EMAIL = 'admin@example.test';

/** Every test runs against the server global-setup.ts started. */
export const test = base.extend({
  baseURL: async ({}, use) => {
    const url = process.env.MV_E2E_BASE_URL;
    if (!url) throw new Error('MV_E2E_BASE_URL is not set: run the suite through its config (npm run e2e)');
    await use(url);
  },
});
export { expect };

async function emailedCode(email: string): Promise<string> {
  const file = join(process.env.MV_E2E_MAIL_DIR ?? '', 'codes', email);
  let code = '';
  await expect
    .poll(
      () => {
        try {
          code = readFileSync(file, 'utf8').trim();
        } catch {
          code = '';
        }
        return code;
      },
      { message: `a code mailed to ${email}`, timeout: 15_000 },
    )
    .toMatch(/^\d+$/);
  return code;
}

/** Signs in on the sign-in screen the page shows, by an emailed code. */
export async function signInByEmail(page: Page, email: string): Promise<void> {
  rmSync(join(process.env.MV_E2E_MAIL_DIR ?? '', 'codes', email), { force: true });
  await page.getByLabel('Email address').fill(email);
  await page.getByRole('button', { name: 'Email me a sign-in code' }).click();
  await page.getByLabel('Sign-in code').fill(await emailedCode(email));
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign out' })).toBeVisible();
}
