import type { Page } from '@playwright/test';
import { FIXTURE, expect, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'search');
});
test.afterAll(async () => {
  await page?.context().close();
});

async function search(page: Page, text: string) {
  await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Search', exact: true }).click();
  await page.getByLabel('Search your media').fill(text);
}

// One box asks the video and the audio searches; each fixture title is
// found by its own and opens its page.
for (const [title, group] of [
  [FIXTURE.film, 'Movies'],
  [FIXTURE.longBook, 'Audiobooks'],
] as const) {
  test(`search finds ${group.toLowerCase()} and opens the page`, async () => {
    await search(page, title);
    await page.getByRole('region', { name: group }).getByRole('link', { name: title, exact: true }).click();
    await expect(page.getByRole('heading', { level: 1, name: title })).toBeVisible();
  });
}

// The e2e audio configuration has no podcasts section, so the server
// mounts no podcasts and must not list them; the web build is served.
test('the server lists the services it runs, so the page offers their searches', async ({ request }) => {
  const info = (await (await request.get('/core/v1/server')).json()) as { services: string[]; search: Record<string, unknown> };
  expect(info.services).toEqual(['video', 'music', 'audiobooks', 'web']);
  expect(Object.keys(info.search).sort()).toEqual(['audiobooks', 'music', 'video']);
});
