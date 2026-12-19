import type { Locator, Page } from '@playwright/test';
import { FIXTURE, expect, openTitle, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'browse');
});
test.afterAll(async () => {
  await page?.context().close();
});

/** Every picture in scope has loaded: answered 200 and decoded to a size. */
async function picturesLoad(scope: Locator, answers: Map<string, number>) {
  const imgs = scope.locator('img');
  await expect(imgs.first()).toBeVisible();
  const n = await imgs.count();
  for (let i = 0; i < n; i++) {
    const img = imgs.nth(i);
    await img.scrollIntoViewIfNeeded();
    await expect.poll(() => img.evaluate((el: HTMLImageElement) => el.complete && el.naturalWidth > 0)).toBe(true);
    const src = await img.evaluate((el: HTMLImageElement) => el.currentSrc);
    expect(answers.get(src)).toBe(200);
  }
}

function artworkAnswers(page: Page) {
  const answers = new Map<string, number>();
  page.on('response', (r) => {
    if (r.request().resourceType() === 'image') answers.set(r.url(), r.status());
  });
  return answers;
}

test('the audiobook list pages past its first page, and its covers load', async () => {
  const answers = artworkAnswers(page);
  await openTitle(page, 'Audiobooks');
  const table = page.getByRole('table', { name: 'Audiobooks' });
  const rows = table.locator('tbody tr');
  await expect(rows).toHaveCount(100);
  const titles = () => table.locator('tbody tr td:first-child a').allInnerTexts();
  const first = await titles();
  await page.getByRole('button', { name: 'Load more' }).click();
  await expect(rows).toHaveCount(FIXTURE.shelf + 2);
  const all = await titles();
  // The second page adds the rest, and repeats nothing of the first.
  expect(new Set(all).size).toBe(all.length);
  expect(all.slice(0, 100)).toEqual(first);
  expect(all).toEqual(expect.arrayContaining([FIXTURE.longBook, FIXTURE.twoPartBook, `${FIXTURE.shelfBook} ${String(FIXTURE.shelf).padStart(3, '0')}`]));
  await expect(page.getByRole('button', { name: 'Load more' })).toHaveCount(0);
  await picturesLoad(rows.first(), answers);
  await picturesLoad(rows.last(), answers);

  await table.getByRole('link', { name: FIXTURE.longBook }).click();
  await picturesLoad(page.locator('.item-head'), answers);
});

test('a film and a series show their posters in the list and on their pages', async () => {
  const answers = artworkAnswers(page);
  for (const [library, title] of [
    [FIXTURE.filmLibrary, FIXTURE.film],
    [FIXTURE.showLibrary, FIXTURE.show],
  ]) {
    await openTitle(page, 'Video', library!);
    const row = page.getByRole('table', { name: 'Videos' }).getByRole('row').filter({ hasText: title });
    await picturesLoad(row, answers);
    await row.getByRole('link', { name: title }).click();
    await picturesLoad(page.locator('.item-head'), answers);
  }
});
