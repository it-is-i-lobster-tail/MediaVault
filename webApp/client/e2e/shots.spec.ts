import { mkdirSync } from 'node:fs';
import { join } from 'node:path';
import { expect, test } from '@playwright/test';
import { go, signIn } from './helpers';

// Screenshots of every screen in light and dark, for design review. Runs only
// when CONSOLE_E2E_SHOTS names an output directory.
const dir = process.env.CONSOLE_E2E_SHOTS;
const screens: [string, string][] = [
  ['Dashboard', 'dashboard'],
  ['Libraries', 'libraries'],
  ['Accounts', 'accounts'],
  ['Devices', 'devices'],
  ['Permissions', 'permissions'],
  ['Podcasts', 'podcasts'],
  ['Downloads & transcoding', 'downloads'],
  ['Security', 'security'],
  ['System', 'system'],
  ['Audit', 'audit'],
];

test.describe('screenshots', () => {
  test.skip(!dir, 'set CONSOLE_E2E_SHOTS to an output directory');
  for (const scheme of ['light', 'dark'] as const) {
    test(`every screen (${scheme})`, async ({ page }) => {
      mkdirSync(dir!, { recursive: true });
      await page.setViewportSize({ width: 1440, height: 1000 });
      await page.emulateMedia({ colorScheme: scheme });
      await signIn(page);
      for (const [label, file] of screens) {
        await go(page, label);
        await expect(page.getByRole('status').filter({ hasText: /^(Loading|Drawing)/ })).toHaveCount(0);
        await page.screenshot({ path: join(dir!, `${file}-${scheme}.png`), fullPage: true });
      }
      await page.goto('/');
      await page.getByRole('button', { name: 'Sign out' }).click();
      await expect(page.getByLabel('Bootstrap secret')).toBeVisible();
      await page.screenshot({ path: join(dir!, `sign-in-${scheme}.png`) });
    });
  }
});
