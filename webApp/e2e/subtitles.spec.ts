import type { Page } from '@playwright/test';
import { FIXTURE, expect, openTitle, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'subtitles');
});
test.afterAll(async () => {
  await page?.context().close();
});

// The film carries a text subtitle in its MP4 (mov_text): a direct play
// gets it as a WebVTT track element, and its cues load.
test('a text subtitle in the file is a track whose cues load', async () => {
  await openTitle(page, 'Video', FIXTURE.filmLibrary, FIXTURE.film);
  await page.getByRole('button', { name: 'Play', exact: true }).click();
  const track = page.locator('video track[kind="subtitles"]');
  await expect(track).toHaveCount(1);
  await expect(track).toHaveAttribute('srclang', /^en/);
  await track.evaluate((el: HTMLTrackElement) => {
    el.track.mode = 'showing';
  });
  await expect.poll(() => track.evaluate((el: HTMLTrackElement) => el.track.cues?.length ?? 0), { timeout: 20_000 }).toBeGreaterThan(0);
  expect(await track.evaluate((el: HTMLTrackElement) => el.readyState)).toBe(2); // LOADED
  expect(await track.evaluate((el: HTMLTrackElement) => (el.track.cues![0] as VTTCue).text)).toBe('Fixture subtitle line');
});
