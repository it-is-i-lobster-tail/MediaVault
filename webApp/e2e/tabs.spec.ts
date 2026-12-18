import type { Page } from '@playwright/test';
import { ADMIN_EMAIL, expect, signInByEmail, test } from './lib';

// Tabs share the session's cookies. When both find the access token gone
// at once, they must take turns: a refresh token presented again after it
// was rotated is a reuse, and a reuse ends the session.
test('two tabs that refresh at once both stay signed in', async ({ page, context }) => {
  await page.goto('/admin');
  await signInByEmail(page, ADMIN_EMAIL);
  const other = await context.newPage();
  await other.goto('/admin');
  await expect(other.getByRole('button', { name: 'Sign out' })).toBeVisible();

  const refreshes: { status: number; sent: number; done: number }[] = [];
  const watch = (p: Page) =>
    p.on('request', (request) => {
      if (!request.url().endsWith('/core/v1/auth/refresh')) return;
      const sent = Date.now();
      void request.response().then(async (res) => {
        await res?.finished();
        refreshes.push({ status: res?.status() ?? 0, sent, done: Date.now() });
      });
    });
  watch(page);
  watch(other);
  // Each refresh takes a while to reach the server, so a tab that did not
  // wait its turn would surely send its own during another's.
  await context.route('**/core/v1/auth/refresh', async (route) => {
    await new Promise((r) => setTimeout(r, 300));
    await route.continue();
  });

  // As when tabs come back after a long sleep: the access cookie is gone
  // and both pages ask the server something at the same moment.
  const rounds = 5;
  for (let round = 0; round < rounds; round++) {
    const before = refreshes.length;
    await context.clearCookies({ name: '__Host-mv-admin-access' });
    await Promise.all([page.reload(), other.reload()]);
    for (const p of [page, other]) await expect(p.getByRole('button', { name: 'Sign out' })).toBeVisible();
    await expect.poll(() => refreshes.length).toBeGreaterThan(before);
  }

  expect(refreshes.map((r) => r.status)).toEqual(refreshes.map(() => 200));
  // One after another: none was sent while another was still unanswered.
  const byTime = [...refreshes].sort((a, b) => a.sent - b.sent);
  for (let i = 1; i < byTime.length; i++) expect(byTime[i]!.sent).toBeGreaterThanOrEqual(byTime[i - 1]!.done);
  for (const p of [page, other]) {
    expect((await p.request.get('/core/v1/me', { headers: { 'X-MediaVault-Session': 'admin' } })).status()).toBe(200);
  }
});
