import type { Page, Response } from '@playwright/test';
import { FIXTURE, appSession, expect, openTitle, viewerPage, test } from './lib';

test.describe.configure({ mode: 'serial' });
let page: Page;
test.beforeAll(async ({ browser, baseURL }) => {
  page = await viewerPage(browser, baseURL, 'longplay');
});
test.afterAll(async () => {
  await page?.context().close();
});

const ACCESS = '__Host-mv-app-access';
/** core/auth's access token lifetime. */
const accessLife = 15 * 60_000;

const audio = (page: Page) => page.locator('audio');
const position = (page: Page) => audio(page).evaluate((el: HTMLAudioElement) => el.currentTime);
const trackAudio = (r: Response) => /^\/v1\/tracks\/[^/]+\/audio$/.test(new URL(r.url()).pathname);

/** Opens a book and plays its first part. */
async function playBook(page: Page, title: string) {
  await openTitle(page, 'Audiobooks', title);
  await page.getByRole('button', { name: 'Play', exact: true }).first().click();
  await expect.poll(() => audio(page).evaluate((el: HTMLAudioElement) => !el.paused && el.currentTime > 0.2)).toBe(true);
}

/** The book's stored place, as the server has it. */
async function stored(page: Page, bookId: string) {
  const r = await page.request.get(`/v1/me/progress/${bookId}`, { headers: appSession });
  expect(r.status()).toBe(200);
  return (await r.json()) as { track_id: string; position_ms: number; completed: boolean };
}

async function bookTracks(page: Page, bookId: string) {
  const r = await page.request.get(`/v1/books/${bookId}`, { headers: appSession });
  return ((await r.json()) as { tracks: { id: string }[] }).tracks.map((t) => t.id);
}

// At the end of a part the element pauses and then ends; the end moves the
// place to the start of the next part, and neither the pause nor the stop
// that follows puts it back.
test('the end of a part moves the place to the next part', async () => {
  await playBook(page, FIXTURE.twoPartBook);
  const bookId = decodeURIComponent(new URL(page.url()).pathname.split('/').pop()!);
  const [, second] = await bookTracks(page, bookId);
  const order = audio(page).evaluate(
    (el: HTMLAudioElement) =>
      new Promise<string[]>((done) => {
        const seen: string[] = [];
        el.addEventListener('pause', () => seen.push(`pause${el.ended ? ' ended' : ''}`));
        el.addEventListener('ended', () => {
          seen.push('ended');
          done(seen);
        });
      }),
  );
  expect(await order).toEqual(['pause ended', 'ended']);
  await expect.poll(async () => (await stored(page, bookId)).track_id).toBe(second);

  await page.reload();
  await expect(page.getByText('Resume part 2 at 0:00')).toBeVisible();
  expect(await stored(page, bookId)).toMatchObject({ track_id: second, position_ms: 0, completed: false });
});

// Leaving the page while it plays sends the place with the request that
// survives the page (keepalive) on pagehide.
test('leaving a playing book keeps its place (pagehide, keepalive)', async () => {
  const saves: number[] = [];
  page.on('request', (r) => {
    if (r.method() === 'PUT' && /^\/v1\/me\/progress\//.test(new URL(r.url()).pathname)) saves.push(JSON.parse(r.postData() ?? '{}').position_ms);
  });
  await playBook(page, FIXTURE.longBook);
  const bookId = decodeURIComponent(new URL(page.url()).pathname.split('/').pop()!);
  await audio(page).evaluate((el: HTMLAudioElement) => {
    el.currentTime = 300;
  });
  await expect.poll(async () => (await position(page)) > 300.2).toBe(true);
  const open = saves.length;
  await page.goto('about:blank');
  // Nothing the page sent while it was open had this place: only the save
  // on pagehide can have kept it.
  expect(saves.slice(0, open).every((ms) => ms < 300_000)).toBe(true);

  await page.goto('/');
  await expect.poll(async () => (await stored(page, bookId)).position_ms).toBeGreaterThanOrEqual(300_000);
});

// The browser's clock is moved on past the access token's life, and the
// access cookie is dropped by hand, as the token would be dead by then: a
// track playing all the while keeps playing: the page renews the session
// (by its timer ahead of the expiry, or on the 401 of whichever call meets
// the missing cookie first; one refresh either way) and the element's next
// requests carry the new cookie. The server's own clock is not moved, so
// the token is "expired" only by the dropped cookie.
test('an audiobook part plays on past two access-token expiries', async () => {
  // Last in the file: the clock stays installed in this context.
  await page.clock.install();
  await page.reload();
  const refreshes: number[] = [];
  const media: number[] = [];
  page.on('response', (r) => {
    if (new URL(r.url()).pathname === '/core/v1/auth/refresh') refreshes.push(r.status());
    if (trackAudio(r)) media.push(r.status());
  });
  await playBook(page, FIXTURE.longBook);
  await audio(page).evaluate((el: HTMLAudioElement) => {
    const w = window as unknown as { stalls: string[] };
    w.stalls = [];
    for (const e of ['error', 'pause', 'ended', 'emptied']) el.addEventListener(e, () => w.stalls.push(e));
  });
  // Started without a known expiry, the page refreshes at once to learn it.
  await expect.poll(() => refreshes.length).toBeGreaterThan(0);

  for (let round = 1; round <= 2; round++) {
    const before = refreshes.length;
    await page.context().clearCookies({ name: ACCESS });
    await page.clock.fastForward(accessLife);
    await expect.poll(() => refreshes.length).toBeGreaterThan(before);
    expect((await page.context().cookies()).some((c) => c.name === ACCESS)).toBe(true);
    // A seek far ahead, where the element asks the server again with what
    // the browser holds now (a range it has not loaded, or a revalidation
    // of what it has).
    const ahead = await audio(page).evaluate((el: HTMLAudioElement) => {
      const end = el.buffered.length ? el.buffered.end(el.buffered.length - 1) : el.currentTime;
      return end + 60 < el.duration - 60 ? end + 60 : el.currentTime + 60;
    });
    const asked = media.length;
    await audio(page).evaluate((el: HTMLAudioElement, to) => {
      el.currentTime = to;
    }, ahead);
    await expect.poll(async () => (await position(page)) > ahead + 0.5, { timeout: 15_000 }).toBe(true);
    expect(media.length).toBeGreaterThan(asked);
  }
  expect(refreshes).toEqual(refreshes.map(() => 200));
  expect(media.filter((s) => ![200, 206, 304].includes(s))).toEqual([]);
  expect(await page.evaluate(() => (window as unknown as { stalls: string[] }).stalls)).toEqual([]);
  expect(await audio(page).evaluate((el: HTMLAudioElement) => !el.paused && !el.error)).toBe(true);
});
