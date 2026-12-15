import AxeBuilder from '@axe-core/playwright';
import { expect, test, type Page } from '@playwright/test';
import { go, signIn, unique } from './helpers';

// axe needs to inject its script; the app's CSP and Trusted Types are
// verified separately (security.spec.ts), so this context bypasses them.
test.use({ bypassCSP: true });

const screens = ['Dashboard', 'Libraries', 'Accounts', 'Devices', 'Permissions', 'Podcasts', 'Downloads & transcoding', 'Security', 'System', 'Audit'];

const tags = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'];

async function audit(page: Page, label: string) {
  const r = await new AxeBuilder({ page }).withTags(tags).analyze();
  const found = r.violations.map((v) => `${v.id} (${v.impact}): ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`);
  expect(found, `axe on ${label}`).toEqual([]);
}

/** Waits until the screen has no loading indicator (some screens poll, so
 * the network never goes idle). */
async function settled(page: Page) {
  await expect(page.getByRole('status').filter({ hasText: /^(Loading|Drawing)/ })).toHaveCount(0);
}

/** No horizontal page scroll: long names must wrap inside the viewport. */
async function fitsWidth(page: Page, label: string) {
  const overflow = await page.evaluate(() => document.scrollingElement!.scrollWidth - window.innerWidth);
  expect(overflow, `${label} overflows by ${overflow}px`).toBeLessThanOrEqual(0);
}

test.describe.serial('accessibility and layout', () => {
  // A long unbreakable name with an RTL override in the middle.
  const id = unique('a11y');
  const longName = `L${'o'.repeat(90)}ng‮evil`;

  test('sign-in page has no axe violations', async ({ page }) => {
    await page.goto('/');
    await expect(page.getByLabel('Bootstrap secret')).toBeVisible();
    await audit(page, 'sign-in');
  });

  for (const scheme of ['light', 'dark'] as const) {
    test(`every screen has no axe violations (${scheme})`, async ({ page }) => {
      await page.emulateMedia({ colorScheme: scheme });
      await signIn(page);
      for (const label of screens) {
        await go(page, label);
        await settled(page);
        await audit(page, `${label} (${scheme})`);
      }
    });
  }

  test('the skip link moves focus to main', async ({ page }) => {
    await signIn(page);
    await page.keyboard.press('Tab');
    const skip = page.getByRole('link', { name: 'Skip to content' });
    await expect(skip).toBeFocused();
    await page.keyboard.press('Enter');
    await expect(page.getByRole('main')).toBeFocused();
  });

  test('a confirmation dialog has no axe violations and the page behind it is inert', async ({ page }) => {
    await signIn(page);
    await go(page, 'Accounts');
    const form = page.getByRole('form', { name: 'Create account' });
    await form.getByLabel('Display name').fill(longName);
    await form.getByLabel('Account id (optional)').fill(id);
    await form.getByRole('button', { name: 'Create account' }).click();
    await expect(page.getByRole('status').filter({ hasText: id })).toBeVisible();
    const row = page.getByRole('row').filter({ hasText: id });
    await row.getByRole('button', { name: 'Disable' }).click();
    const dialog = page.getByRole('alertdialog');
    await expect(dialog).toBeVisible();
    // The title shows the name without its bidi control.
    await expect(dialog.getByRole('heading')).toHaveText(`Disable ${longName.replace('‮', '')}?`);
    expect(await page.evaluate(() => (document.getElementById('root') as HTMLElement).inert)).toBe(true);
    await audit(page, 'confirm dialog');
    await dialog.getByRole('button', { name: 'Cancel' }).click();
    expect(await page.evaluate(() => (document.getElementById('root') as HTMLElement).inert)).toBe(false);
  });

  test('long and right-to-left names stay inside a 390 px viewport', async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 844 });
    await signIn(page);
    for (const label of ['Accounts', 'Permissions', 'Devices', 'Security', 'System', 'Audit']) {
      await go(page, label);
      await settled(page);
      await fitsWidth(page, label);
    }
    await page.goto(`/accounts/${id}`);
    const h1 = page.getByRole('heading', { level: 1 });
    await expect(h1).toContainText('Looo');
    await fitsWidth(page, 'account detail');
    // The name is isolated so the override cannot reorder the page around it.
    expect(await h1.evaluate((el) => getComputedStyle(el.querySelector('bdi')!).unicodeBidi)).toBe('isolate');
    await audit(page, 'account detail at 390 px');
  });
});
