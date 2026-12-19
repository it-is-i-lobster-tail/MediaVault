import { readFileSync, rmSync } from 'node:fs';
import { join } from 'node:path';
import { test as base, expect, type Browser, type Page } from '@playwright/test';

/** The first admin, made by `mediavault user create --admin --email`. */
export const ADMIN_EMAIL = 'admin@example.test';

/**
 * The media pages' users, one per spec file (made by media.ts): not admins,
 * granted each fixture library. An address gets 10 sign-in codes an hour, so no
 * file spends another's.
 */
export const VIEWERS = ['browse', 'search', 'progress', 'subtitles', 'longplay'] as const;
export type Viewer = (typeof VIEWERS)[number];
export const viewerEmail = (v: Viewer) => `viewer-${v}@example.test`;

export const sharingOwner = { display_name: 'Film Owner', email: 'owner@example.test' };
export const sharingRecipient = { display_name: 'Film Recipient', email: 'recipient@example.test' };

export const sharingLibrary = 'Private Cinema';
export const sharingFilm = 'Private Screening';

/** The generated library's titles (media.ts). */
export const FIXTURE = {
  filmLibrary: 'Fixture Films',
  showLibrary: 'Fixture Shows',
  film: 'Fixture Film',
  show: 'Fixture Show',
  episode: 'Fixture Pilot',
  author: 'Fixture Author',
  longBook: 'Fixture Long Book',
  twoPartBook: 'Fixture Two Part Book',
  shelfBook: 'Fixture Shelf Book',
  /** More books than the audiobook list's first page holds (100). */
  shelf: 101,
};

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
  // The suite starts more email sign-ins from 127.0.0.1 than the server's
  // per-address start limit lets through at once: wait as it says, never
  // raise the limit for the tests.
  for (let attempt = 0; ; attempt++) {
    const started = page.waitForResponse((r) => r.url().endsWith('/core/v1/auth/email/start'));
    await page.getByRole('button', { name: 'Email me a sign-in code' }).click();
    const res = await started;
    if (res.status() !== 429 || attempt === 5) break;
    const secs = Number(res.headers()['retry-after'] ?? '30') || 30;
    console.log(`email start limited (429): waiting ${secs} s`);
    base.info().setTimeout(base.info().timeout + secs * 1000 + 5000);
    await page.waitForTimeout(secs * 1000 + 250);
  }
  await page.getByLabel('Sign-in code').fill(await emailedCode(email));
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await expect(page.getByRole('button', { name: 'Sign out' })).toBeVisible();
}

/**
 * A page of its own context with a media pages' user signed in. A spec
 * file signs in once and its tests share the page (serial): the server
 * starts at most 10 sign-ins per 30 s from one client address, for the
 * whole suite.
 */
export async function viewerPage(browser: Browser, baseURL: string | undefined, v: Viewer): Promise<Page> {
  const page = await (await browser.newContext({ baseURL })).newPage();
  await page.goto('/');
  await signInByEmail(page, viewerEmail(v));
  return page;
}

/**
 * Opens a page by following its links from the home page's navigation,
 * loading more of a list until the link is in it: lists are in id order,
 * so a title can be on any page.
 */
export async function openTitle(page: Page, section: 'Video' | 'Audiobooks', ...links: string[]): Promise<void> {
  await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: section, exact: true }).click();
  const more = page.getByRole('button', { name: 'Load more' });
  const rows = page.locator('main tbody tr');
  for (const name of links) {
    const link = page.getByRole('link', { name, exact: true });
    await expect(link.or(more).first()).toBeVisible();
    while (!(await link.isVisible())) {
      const n = await rows.count();
      await more.click();
      await expect.poll(() => rows.count()).toBeGreaterThan(n);
    }
    await link.click();
  }
}

/** The media pages' API calls from a test: the session header the pages send. */
export const appSession = { 'X-MediaVault-Session': 'app' };
