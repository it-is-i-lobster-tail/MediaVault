import type { Page } from '@playwright/test';
import { FIXTURE, expect, openTitle, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'progress');
});
test.afterAll(async () => {
  await page?.context().close();
});

/** Starts the item page's player and waits until the video plays. */
async function play(page: Page) {
  await page.getByRole('button', { name: 'Play', exact: true }).click();
  const v = page.locator('video');
  await expect.poll(() => v.evaluate((el: HTMLVideoElement) => !el.paused && el.readyState >= HTMLMediaElement.HAVE_FUTURE_DATA)).toBe(true);
  return v;
}

/** Moves the playing video to s seconds and waits until it plays on from there. */
async function seekTo(page: Page, s: number) {
  const v = page.locator('video');
  await v.evaluate((el: HTMLVideoElement, to) => {
    el.currentTime = to;
  }, s);
  await expect.poll(() => v.evaluate((el: HTMLVideoElement, to) => !el.seeking && el.currentTime > to, s)).toBe(true);
}

const at = (page: Page) => page.locator('video').evaluate((el: HTMLVideoElement) => el.currentTime);

/**
 * Pauses at about 40 s, reloads, and plays again: the video starts there.
 * Not 20 s: the server counts a position under 30 s as an accidental start
 * and keeps none.
 */
async function pausedThenResumed(page: Page) {
  await play(page);
  await seekTo(page, 40);
  const saved = page.waitForResponse((r) => /\/api\/v1\/playback\/sessions\/[^/]+\/progress$/.test(new URL(r.url()).pathname) && r.request().method() === 'POST');
  await page.locator('video').evaluate((el: HTMLVideoElement) => el.pause());
  expect((await saved).status()).toBeLessThan(300);
  const pausedAt = await at(page);

  await page.reload();
  await expect(page.getByText(/Resume at 0:4\d/)).toBeVisible();
  await play(page);
  const resumed = await at(page);
  expect(resumed).toBeGreaterThanOrEqual(pausedAt - 1);
  expect(resumed).toBeLessThan(pausedAt + 3);
}

test('a film paused at 40 s resumes there after a reload', async () => {
  await openTitle(page, 'Video', FIXTURE.filmLibrary, FIXTURE.film);
  await pausedThenResumed(page);
});

test('an episode paused at 40 s resumes there after a reload', async () => {
  await openTitle(page, 'Video', FIXTURE.showLibrary, FIXTURE.show);
  await page.getByRole('table', { name: 'All episodes' }).getByRole('link', { name: new RegExp(FIXTURE.episode) }).click();
  await pausedThenResumed(page);
});

test('leaving the page while it plays keeps the place (pagehide, keepalive)', async () => {
  await openTitle(page, 'Video', FIXTURE.filmLibrary, FIXTURE.film);
  const item = page.url();
  const sent: number[] = [];
  page.on('request', (r) => {
    if (/\/api\/v1\/playback\/sessions\//.test(new URL(r.url()).pathname)) sent.push(JSON.parse(r.postData() ?? '{}').position_ms ?? 0);
  });
  await play(page);
  await seekTo(page, 60);
  const left = await at(page);
  const open = sent.length;
  await page.goto('about:blank');
  // Nothing the page sent while it was open had this place: only the stop
  // on pagehide, with its position, can have kept it.
  expect(sent.slice(0, open).every((ms) => ms < 60_000)).toBe(true);

  await page.goto(item);
  await expect(page.getByText(/Resume at 1:0\d/)).toBeVisible();
  await play(page);
  expect(await at(page)).toBeGreaterThanOrEqual(left - 1);
});
