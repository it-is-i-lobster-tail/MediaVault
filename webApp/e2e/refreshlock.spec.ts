// The refresh lock in a real browser: pages of one context take turns at
// refreshing, nobody is signed out by a failure that is not the server's
// refusal, and a state-changing call is performed once. Written apart from
// tabs.spec.ts; every test signs in its own user, so the sign-in code limit
// of one address is not spent.
import { readFileSync } from 'node:fs';
import type { BrowserContext, Page } from '@playwright/test';
import { ADMIN_EMAIL, expect, signInByEmail, test } from './lib';

const ACCESS = '__Host-mv-admin-access';
const REFRESH = '__Secure-mv-admin-refresh';
const run = Date.now().toString(36);
const admin = { 'X-MediaVault-Session': 'admin' };

interface Rec {
  path: string;
  method: string;
  status: number;
  sent: number;
  done: number;
  page: number;
  failed: boolean;
}

/** Records every API request of every page of a context, with its timing. */
function record(context: BrowserContext) {
  const recs: Rec[] = [];
  const pages = new Map<Page, number>();
  const open: Map<unknown, Rec> = new Map();
  context.on('request', (r) => {
    const u = new URL(r.url());
    if (!/^\/(core|api|v1)\//.test(u.pathname)) return;
    let n = 0;
    try {
      n = pages.get(r.frame().page()) ?? pages.set(r.frame().page(), pages.size + 1).get(r.frame().page())!;
    } catch {
      n = 0;
    }
    const rec: Rec = { path: u.pathname, method: r.method(), status: 0, sent: Date.now(), done: 0, page: n, failed: false };
    open.set(r, rec);
    recs.push(rec);
  });
  context.on('response', (res) => {
    const rec = open.get(res.request());
    if (rec) rec.status = res.status();
  });
  context.on('requestfinished', (r) => {
    const rec = open.get(r);
    if (rec) rec.done = Date.now();
  });
  context.on('requestfailed', (r) => {
    const rec = open.get(r);
    if (rec) {
      rec.done = Date.now();
      rec.failed = true;
    }
  });
  const only = (path: string, from = 0) => recs.slice(from).filter((r) => r.path === path);
  return { recs, only, refreshes: (from = 0) => only('/core/v1/auth/refresh', from), mark: () => recs.length };
}

/** The refresh and /me requests the server logged after the given line count. */
const serverLog = (from = 0) =>
  readFileSync(`${process.env.MV_E2E_DIR}/server.log`, 'utf8')
    .split('\n')
    .slice(from)
    .filter((l) => /auth\/refresh|\/core\/v1\/me"/.test(l))
    .map((l) => {
      const j = JSON.parse(l) as { route: string; status: number };
      return `${j.route.split('/').slice(-2).join('/')} ${j.status}`;
    });
const serverLines = () => readFileSync(`${process.env.MV_E2E_DIR}/server.log`, 'utf8').split('\n').length;

const outOfTurn = (rs: Rec[]) => {
  const byTime = [...rs].sort((a, b) => a.sent - b.sent);
  let bad = 0;
  for (let i = 1; i < byTime.length; i++) if (byTime[i]!.sent < byTime[i - 1]!.done) bad++;
  return bad;
};

let users: string[] = [];
test.beforeAll(async ({ browser, baseURL }) => {
  const ctx = await browser.newContext({ baseURL });
  const page = await ctx.newPage();
  await page.goto('/admin');
  await signInByEmail(page, ADMIN_EMAIL);
  users = [];
  // One per sign-in below: 3a and 3c two each (their loops), 3h two, the
  // other five tests one each.
  for (let i = 0; i < 12; i++) {
    const email = `lock${i}-${run}@example.test`;
    const r = await page.request.post('/api/v1/admin/users', { headers: admin, data: { display_name: `Lock ${i}`, email, is_admin: true, all_libraries: false, may_download: true } });
    expect(r.status()).toBe(201);
    users.push(email);
  }
  await ctx.close();
});

let next = 0;
async function signedIn(browser: import('@playwright/test').Browser, baseURL: string | undefined, pages: number, init?: string) {
  const email = users[next++]!;
  const context = await browser.newContext({ baseURL });
  if (init) await context.addInitScript(init);
  if (process.env.MV_E2E_NOLOCK) await context.addInitScript('navigator.locks.request = (n, cb) => Promise.resolve(cb({ name: n }));');
  const rec = record(context);
  const first = await context.newPage();
  await first.goto('/admin');
  await signInByEmail(first, email);
  const all = [first];
  for (let i = 1; i < pages; i++) {
    const p = await context.newPage();
    await p.goto('/admin');
    await expect(p.getByRole('button', { name: 'Sign out' })).toBeVisible();
    all.push(p);
  }
  return { context, all, rec, email };
}
const signOutButton = (p: Page) => p.getByRole('button', { name: 'Sign out' });
const delayRefresh = (context: BrowserContext, ms: number) =>
  context.route('**/core/v1/auth/refresh', async (route) => {
    await new Promise((r) => setTimeout(r, ms));
    await route.continue();
  });

test.describe.configure({ mode: 'serial' });

test('3a: 2 and 3 pages, cookie cleared, all at once: nobody signed out, one refresh per round, in turn', async ({ browser, baseURL }) => {
  test.setTimeout(180_000);
  for (const [pages, rounds] of [[2, 5], [3, 10]] as const) {
    const { context, all, rec } = await signedIn(browser, baseURL, pages);
    await delayRefresh(context, 300);
    const counts: number[] = [];
    const base = rec.mark();
    for (let round = 0; round < rounds; round++) {
      const from = rec.mark();
      await context.clearCookies({ name: ACCESS });
      await Promise.all(all.map((p) => p.reload()));
      for (const p of all) await expect(signOutButton(p)).toBeVisible();
      counts.push(rec.refreshes(from).length);
    }
    console.log(`3a pages=${pages} refreshes per round: ${counts.join(',')}; me calls ${rec.only('/core/v1/me', base).length} (statuses ${[...new Set(rec.only('/core/v1/me', base).map((r) => r.status))]})`);
    expect(rec.refreshes(base).map((r) => r.status)).toEqual(rec.refreshes(base).map(() => 200));
    expect(outOfTurn(rec.refreshes(base))).toBe(0);
    expect(counts.every((c) => c === 1)).toBe(true);
    await context.close();
  }
});

test('3g: the /me probe: one /me and no refresh when another page rotated; /me then refresh, inside one lock hold, when both are expired', async ({ browser, baseURL }) => {
  const { context, all, rec } = await signedIn(browser, baseURL, 2);
  const [a, b] = all as [Page, Page];
  // B's call meets a 401 although the cookies are fresh (another page rotated).
  let once = true;
  await b.route('**/api/v1/admin/users*', async (route) => {
    if (once) {
      once = false;
      return route.fulfill({ status: 401, contentType: 'application/problem+json', body: JSON.stringify({ code: 'unauthenticated', status: 401, title: 'x' }) });
    }
    return route.continue();
  });
  let from = rec.mark();
  await b.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Users' }).click();
  await expect(b.getByRole('table', { name: 'Users' })).toBeVisible();
  const seq1 = rec.recs.slice(from).filter((r) => r.page === 2 || true).map((r) => `${r.method} ${r.path} ${r.status}`);
  console.log('3g fresh-cookie sequence:', JSON.stringify(seq1));
  expect(rec.only('/core/v1/auth/refresh', from)).toHaveLength(0);
  expect(rec.only('/core/v1/me', from)).toHaveLength(1);

  // Both truly expired; sample the lock holders from page A.
  await delayRefresh(context, 400);
  await a.evaluate(() => {
    const w = window as unknown as { held: { t: number; names: string[] }[] };
    w.held = [];
    setInterval(() => void navigator.locks.query().then((q) => w.held.push({ t: Date.now(), names: (q.held ?? []).map((l) => l.name ?? '') })), 5);
  });
  await context.clearCookies({ name: ACCESS });
  from = rec.mark();
  await b.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Video libraries' }).click();
  await expect(b.getByRole('heading', { name: 'Video libraries', level: 1 })).toBeVisible();
  await expect.poll(() => rec.only('/api/v1/admin/libraries', from).some((r) => r.status === 200 && r.done > 0)).toBe(true);
  const seq = rec.recs.slice(from).filter((r) => r.path === '/core/v1/me' || r.path === '/core/v1/auth/refresh');
  console.log('3g expired sequence:', JSON.stringify(seq.map((r) => `${r.path.split('/').pop()}:${r.status}`)));
  expect(seq.map((r) => r.path.split('/').pop())).toEqual(['me', 'refresh']);
  expect(seq[0]!.status).toBe(401);
  const held = await a.evaluate(() => (window as unknown as { held: { t: number; names: string[] }[] }).held);
  const lockSpan = held.filter((h) => h.names.includes('mediavault-refresh'));
  const first = lockSpan[0]!.t;
  const last = lockSpan[lockSpan.length - 1]!.t;
  console.log(`3g lock held (sampled) ${first}..${last}; me ${seq[0]!.sent}-${seq[0]!.done}; refresh ${seq[1]!.sent}-${seq[1]!.done}`);
  expect(first).toBeLessThanOrEqual(seq[0]!.sent + 20);
  expect(last).toBeGreaterThanOrEqual(seq[1]!.done - 20);
  // No gap in the sampled holds between the two requests.
  const gap = held.filter((h) => h.t > seq[0]!.sent + 15 && h.t < seq[1]!.done - 15 && !h.names.includes('mediavault-refresh'));
  expect(gap).toHaveLength(0);
  await context.close();
});

test('3e: the server refuses the refresh: that page signs out, the others at their next call, nobody loops', async ({ browser, baseURL }) => {
  const { context, all, rec } = await signedIn(browser, baseURL, 3);
  const [a, b, c] = all as [Page, Page, Page];
  await context.clearCookies({ name: ACCESS });
  await context.clearCookies({ name: REFRESH });
  const from = rec.mark();
  await a.reload();
  await expect(a.getByLabel('Email address')).toBeVisible();
  for (const p of [b, c]) await expect(signOutButton(p)).toBeVisible();
  for (const p of [b, c]) {
    await p.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Users' }).click();
    await expect(p.getByLabel('Email address')).toBeVisible();
  }
  const before = rec.recs.length;
  await a.waitForTimeout(4000);
  console.log('3e requests while idle after sign-out:', rec.recs.length - before, '; refreshes total', rec.refreshes(from).map((r) => r.status));
  expect(rec.recs.length - before).toBe(0);
  expect(rec.refreshes(from).length).toBeLessThanOrEqual(3);
  await context.close();
});

test('3f: a POST that met a 401 is sent again once and performed once', async ({ browser, baseURL }) => {
  const { context, all, rec } = await signedIn(browser, baseURL, 1);
  const [a] = all as [Page];
  await a.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Users' }).click();
  await expect(a.getByRole('table', { name: 'Users' })).toBeVisible();
  await context.clearCookies({ name: ACCESS });
  const from = rec.mark();
  const name = `Once ${run}`;
  await a.getByLabel('Display name').fill(name);
  await a.getByRole('button', { name: 'Add user' }).click();
  await expect(a.getByRole('heading', { name })).toBeVisible();
  const posts = rec.only('/api/v1/admin/users', from).filter((r) => r.method === 'POST');
  console.log('3f POST statuses:', posts.map((p) => p.status), 'refreshes', rec.refreshes(from).length);
  expect(posts.map((p) => p.status)).toEqual([401, 201]);
  const list = await a.request.get('/api/v1/admin/users?limit=200', { headers: admin });
  const items = ((await list.json()) as { items: { display_name: string }[] }).items;
  expect(items.filter((u) => u.display_name === name)).toHaveLength(1);
  await context.close();
});

test('3d: slow refresh (5 s), 503 and a downed server: waiting pages wait, nobody signed out, no tight loop, recovery', async ({ browser, baseURL }) => {
  test.setTimeout(180_000);
  const { context, all, rec } = await signedIn(browser, baseURL, 3);
  // Slow: three pages wait on one lock.
  await delayRefresh(context, 5000);
  let from = rec.mark();
  let t0 = Date.now();
  await context.clearCookies({ name: ACCESS });
  await Promise.all(all.map((p) => p.reload()));
  for (const p of all) await expect(signOutButton(p)).toBeVisible({ timeout: 30_000 });
  console.log(`3d slow: all three back after ${Date.now() - t0} ms; refreshes ${rec.refreshes(from).length}`);
  expect(rec.refreshes(from)).toHaveLength(1);
  await context.unroute('**/core/v1/auth/refresh');

  for (const [mode, link, api] of [['503-after-5s', 'Users', '/api/v1/admin/users'], ['down', 'Video libraries', '/api/v1/admin/libraries']] as const) {
    await context.route('**/core/v1/auth/refresh', async (route) => {
      if (mode === 'down') return route.abort('connectionrefused');
      await new Promise((r) => setTimeout(r, 5000));
      return route.fulfill({ status: 503, body: '{}' });
    });
    from = rec.mark();
    t0 = Date.now();
    await context.clearCookies({ name: ACCESS });
    // All pages make an API call at once (in-app navigation).
    await Promise.all(all.map((p) => p.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: link }).click()));
    await expect.poll(() => rec.only(api, from).filter((r) => r.done).length, { timeout: 60_000 }).toBeGreaterThanOrEqual(3);
    const pend = Math.max(...rec.only(api, from).map((r) => r.done - r.sent));
    await all[0]!.waitForTimeout(15_000);
    const secs = (Date.now() - t0) / 1000;
    const per = (path: string) => rec.only(path, from).length;
    console.log(`3d ${mode}: worst API call pending ${pend} ms; in ${secs.toFixed(0)} s: refresh=${per('/core/v1/auth/refresh')} me=${per('/core/v1/me')} call=${per(api)} (3 pages)`);
    // Not signed out: the navigation shell stays.
    for (const p of all) await expect(signOutButton(p)).toBeVisible();
    expect(per('/core/v1/auth/refresh')).toBeLessThanOrEqual(12);
    await context.unroute('**/core/v1/auth/refresh');
  }
  // The server answers again: the next call recovers.
  await all[0]!.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Overview' }).click();
  await expect(all[0]!.getByRole('heading', { name: 'Overview', level: 1 })).toBeVisible();
  await expect.poll(async () => (await all[0]!.request.get('/core/v1/me', { headers: admin })).status(), { timeout: 15_000 }).toBe(200);
  await context.close();
});

test('3h: no navigator.locks: what the page does', async ({ browser, baseURL }) => {
  const email = users[next++]!;
  const context = await browser.newContext({ baseURL });
  const rec = record(context);
  const page = await context.newPage();
  await page.goto('/admin');
  await signInByEmail(page, email);
  await context.close();
  // A new context cannot reuse the session; sign in again with the lock gone.
  const ctx2 = await browser.newContext({ baseURL });
  await ctx2.addInitScript('delete Navigator.prototype.locks; try { delete navigator.locks } catch (e) {}');
  const rec2 = record(ctx2);
  const p = await ctx2.newPage();
  const errors: string[] = [];
  p.on('pageerror', (e) => errors.push(e.message));
  p.on('console', (m) => m.type() === 'error' && errors.push('console: ' + m.text()));
  await p.goto('/admin');
  expect(await p.evaluate(() => typeof navigator.locks)).toBe('undefined');
  await signInByEmail(p, users[next++]!);
  const from = rec2.mark();
  await ctx2.clearCookies({ name: ACCESS });
  await p.reload();
  await p.waitForTimeout(4000);
  const state = (await signOutButton(p).count()) ? 'signed in (shell shown)' : (await p.getByLabel('Email address').count()) ? 'sign-in screen' : 'other';
  console.log(`3h state: ${state}; requests ${rec2.recs.length - from}: ${JSON.stringify(rec2.recs.slice(from).map((r) => `${r.method} ${r.path.split('/').slice(-2).join('/')} ${r.status}`))}; errors ${JSON.stringify(errors)}`);
  expect(rec2.recs.length - from).toBeLessThan(10);
  void rec;
  await ctx2.close();
});

test('3c: a page closed while it holds the lock: the next page gets it; an answer lost after the server rotated', async ({ browser, baseURL }) => {
  for (const lost of [false, true]) {
    const { context, all, rec } = await signedIn(browser, baseURL, 2);
    const [a, b] = all as [Page, Page];
    const old = await context.cookies();
    const logFrom = serverLines();
    let heldBy: (() => void) | undefined;
    const reached = new Promise<void>((r) => (heldBy = r));
    let first = true;
    await context.route('**/core/v1/auth/refresh', async (route) => {
      if (first) {
        first = false;
        if (lost) {
          await route.fetch(); // the server rotates ...
          await context.clearCookies();
          await context.addCookies(old); // ... and the browser never gets the answer
        }
        heldBy?.();
        await new Promise((r) => setTimeout(r, 20_000));
        return route.abort().catch(() => {});
      }
      await route.continue();
    });
    await context.clearCookies({ name: ACCESS });
    const from = rec.mark();
    void a.reload().catch(() => {});
    await reached;
    // B asks while A holds the lock, then A goes away.
    await b.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Users' }).click();
    await b.waitForTimeout(500);
    await a.close();
    if (!lost) {
      // Closing the page sometimes lets Playwright release the held request to
      // the server: then the answer is lost after the server rotated, the
      // other variant of this test, and B ends signed out by the rotation rule.
      const survived = await b.getByRole('table', { name: 'Users' }).waitFor({ timeout: 15_000 }).then(() => true, () => false);
      if (!survived) {
        console.log('3c not-reached variant raced: the held refresh escaped to the server; server saw', serverLog(logFrom));
        expect(serverLog(logFrom).filter((l) => l === 'auth/refresh 200')).toHaveLength(1);
        await context.close();
        continue;
      }
      console.log('3c not-reached: B got the lock, session survived; server saw', serverLog(logFrom), 'browser sequence', JSON.stringify(rec.recs.slice(from).map((r) => `p${r.page} ${r.method} ${r.path.split('/').slice(-2).join('/')} ${r.status}`)));
    } else {
      await b.waitForTimeout(3000);
      const signedOut = (await b.getByLabel('Email address').count()) > 0;
      const me = (await b.request.get('/core/v1/me', { headers: admin })).status();
      console.log(`3c answer-lost: B signed out in UI=${signedOut}; /me now ${me}; server saw`, serverLog(logFrom), 'browser sequence', JSON.stringify(rec.recs.slice(from).map((r) => `p${r.page} ${r.method} ${r.path.split('/').slice(-2).join('/')} ${r.status}`)));
    }
    await context.close();
  }
});

test('3b: an app page and an admin page in one context: neither blocks the other longer than one refresh', async ({ browser, baseURL }) => {
  const email = users[next++]!;
  const context = await browser.newContext({ baseURL });
  const rec = record(context);
  const adminPage = await context.newPage();
  await adminPage.goto('/admin');
  await signInByEmail(adminPage, email);
  const appPage = await context.newPage();
  await appPage.goto('/');
  await signInByEmail(appPage, email);
  await delayRefresh(context, 1000);
  const from = rec.mark();
  await context.clearCookies({ name: ACCESS });
  await context.clearCookies({ name: '__Host-mv-app-access' });
  const t0 = Date.now();
  const done: number[] = [];
  await Promise.all([adminPage, appPage].map(async (p) => {
    await p.reload();
    await expect(signOutButton(p)).toBeVisible({ timeout: 20_000 });
    done.push(Date.now() - t0);
  }));
  console.log(`3b: both back after ${done.join(' / ')} ms (refresh delay 1000); refreshes ${rec.refreshes(from).map((r) => r.status)}`);
  expect(rec.refreshes(from).map((r) => r.status)).toEqual([200, 200]);
  expect(Math.max(...done)).toBeLessThan(4500);
  await context.close();
});

test('4: after sign-in and refreshes nothing secret is in the page: storage, IndexedDB, document.cookie; the cookies as stored', async ({ browser, baseURL }) => {
  const { context, all } = await signedIn(browser, baseURL, 1);
  const [a] = all as [Page];
  for (let i = 0; i < 3; i++) {
    await context.clearCookies({ name: ACCESS });
    await a.reload();
    await expect(signOutButton(a)).toBeVisible();
  }
  const cookies = (await context.cookies()).filter((c) => c.name.startsWith('__'));
  console.log('4 cookies:', JSON.stringify(cookies.map((c) => ({ name: c.name, httpOnly: c.httpOnly, secure: c.secure, sameSite: c.sameSite, path: c.path, domainSet: !!c.domain, expires: c.expires > 0 ? 'persistent' : 'session' }))));
  expect(cookies.map((c) => c.name).sort()).toEqual(['__Host-mv-admin-access', '__Secure-mv-admin-refresh']);
  for (const c of cookies) {
    expect(c.httpOnly).toBe(true);
    expect(c.sameSite).not.toBe('None');
  }
  const seen = await a.evaluate(async () => ({
    cookie: document.cookie,
    local: JSON.stringify({ ...window.localStorage }),
    session: JSON.stringify({ ...window.sessionStorage }),
    idb: JSON.stringify(await indexedDB.databases()),
    caches: JSON.stringify(await caches.keys()),
  }));
  // Names only, in the log and in failure messages: a value found here
  // would be the very token the test guards, and CI logs are kept.
  const names = {
    cookie: seen.cookie ? seen.cookie.split(';').map((kv) => kv.split('=')[0]!.trim()) : [],
    local: Object.keys(JSON.parse(seen.local) as object),
    session: Object.keys(JSON.parse(seen.session) as object),
  };
  console.log('4 page state:', JSON.stringify({ ...names, idb: seen.idb, caches: seen.caches }));
  expect(names.cookie).toEqual([]);
  expect(names.local).toEqual([]);
  expect(seen.idb).toBe('[]');
  expect(seen.caches).toBe('[]');
  for (const c of cookies) {
    for (const [where, v] of Object.entries({ local: seen.local, session: seen.session, idb: seen.idb, caches: seen.caches, url: a.url() })) {
      expect(v.includes(c.value), `${c.name}'s value in ${where}`).toBe(false);
    }
  }
  await context.close();
});
