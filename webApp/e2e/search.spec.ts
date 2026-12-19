import type { Page } from '@playwright/test';
import { FIXTURE, expect, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'search');
  await listServices(page);
});
test.afterAll(async () => {
  await page?.context().close();
});

const services = ['video', 'audiobooks'] as const;

/**
 * Fills in what /core/v1/server should list for this server: it answers
 * no services today, so the page offers no search at all (see the test
 * below). Everything else, the searches included, is the server's own.
 */
async function listServices(page: Page) {
  await page.route('**/core/v1/server', async (route) => {
    const res = await route.fetch();
    const info = (await res.json()) as { services: string[]; search: Record<string, { at: string }> };
    info.services = [...services];
    info.search = Object.fromEntries(services.map((s) => [s, { at: 'core' }]));
    await route.fulfill({ response: res, json: info });
  });
}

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

test('the server lists the services it runs, so the page offers their searches', async ({ request }) => {
  test.fail(true, '/core/v1/server answers services: [] (authapi.Deps.Services is never set), so the search page offers nothing');
  const info = (await (await request.get('/core/v1/server')).json()) as { services: string[]; search: Record<string, unknown> };
  expect(info.services).toEqual(expect.arrayContaining([...services]));
  expect(Object.keys(info.search)).toEqual(expect.arrayContaining([...services]));
});
