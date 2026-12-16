import { expect, test } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { request as httpsRequest } from 'node:https';
import { writeFileSync, mkdirSync } from 'node:fs';
import { join } from 'node:path';
import { consoleLog, origin, secret, signIn } from './helpers';

test.describe('transport', () => {
  test('Chromium negotiates X25519MLKEM768 with the console (CDP and server log)', async ({ page }) => {
    const since = new Date(Date.now() - 1000).toISOString();
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('Network.enable');
    const details: { protocol?: string; keyExchangeGroup?: string; cipher?: string; issuer?: string; subjectName?: string }[] = [];
    cdp.on('Network.responseReceived', (e: { response: { url: string; securityDetails?: (typeof details)[number] } }) => {
      if (e.response.url.startsWith(origin) && e.response.securityDetails) details.push(e.response.securityDetails);
    });
    await page.goto('/');
    await expect(page.getByLabel('Bootstrap secret')).toBeVisible();
    expect(details.length).toBeGreaterThan(0);
    const d = details[0]!;
    expect(d.protocol).toBe('TLS 1.3');
    expect(d.keyExchangeGroup).toBe('X25519MLKEM768');
    // Server side: the console logs the group of every handshake it accepts.
    await expect
      .poll(() => consoleLog(since).filter((l) => l.msg === 'tls_handshake' && String(l.remote ?? '').length > 0 && l.group === 'X25519MLKEM768' && String(l.alpn) === 'h2'))
      .not.toHaveLength(0);
    const hs = consoleLog(since).filter((l) => l.msg === 'tls_handshake' && l.alpn === 'h2');
    const evidence = { cdp: d, server_log: hs.slice(0, 3) };
    mkdirSync('test-results', { recursive: true });
    writeFileSync(join('test-results', 'tls-evidence.json'), JSON.stringify(evidence, null, 2));
    test.info().annotations.push({ type: 'tls', description: JSON.stringify({ cdp: d.keyExchangeGroup, server: hs[0]?.group, offered: hs[0]?.offered_groups }) });
    expect(hs.every((l) => l.group === 'X25519MLKEM768' && l.version === 'TLS1.3')).toBe(true);
  });

  test('without the console CA pin, Chromium refuses the certificate', () => {
    const r = execFileSync(process.execPath, [join(import.meta.dirname, 'no-pin-probe.mjs'), origin], { encoding: 'utf8' });
    expect(r).toContain('ERR_CERT_AUTHORITY_INVALID');
  });

  test('every response carries the security headers', async ({ page }) => {
    const r = await page.goto('/');
    const h = r!.headers();
    expect(h['content-security-policy']).toContain("default-src 'none'");
    expect(h['content-security-policy']).toContain("require-trusted-types-for 'script'");
    expect(h['strict-transport-security']).toContain('max-age=');
    expect(h['x-content-type-options']).toBe('nosniff');
    expect(h['referrer-policy']).toBe('no-referrer');
    expect(h['cross-origin-opener-policy']).toBe('same-origin');
    expect(h['cache-control']).toBe('no-store');
  });

  test('the app runs under the CSP without violations', async ({ page }) => {
    const problems: string[] = [];
    page.on('console', (m) => {
      if (m.type() === 'error') problems.push(m.text());
    });
    page.on('pageerror', (e) => problems.push(e.message));
    await signIn(page);
    for (const label of ['Libraries', 'Accounts', 'Devices', 'Permissions', 'Podcasts', 'Downloads & transcoding', 'Audit']) {
      await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: label }).click();
      await expect(page.getByRole('heading', { level: 1, name: label })).toBeVisible();
    }
    // 404s from planned routes are expected console noise; CSP / Trusted Types errors are not.
    expect(problems.filter((p) => /Content Security Policy|TrustedHTML|Trusted Type|Refused to/i.test(p))).toEqual([]);
  });
});

test.describe('sign-in and request guards', () => {
  test('a wrong secret is refused and not logged', async ({ page }) => {
    const since = new Date(Date.now() - 1000).toISOString();
    await page.goto('/');
    await page.getByLabel('Bootstrap secret').fill('not-the-secret-not-the-secret-not-the-secret');
    await page.getByRole('button', { name: 'Sign in' }).click();
    await expect(page.getByRole('alert')).toContainText('That secret is not right');
    const log = JSON.stringify(consoleLog(since));
    expect(log).not.toContain('not-the-secret');
    expect(log).not.toContain(secret());
  });

  test('a state-changing request without the CSRF token is refused', async ({ page }) => {
    await signIn(page);
    const body = JSON.stringify({ display_name: 'No CSRF' });
    const noToken = await page.request.post('/api/admin/accounts', { headers: { 'Content-Type': 'application/json', Origin: origin }, data: body });
    expect(noToken.status()).toBe(403);
    expect(((await noToken.json()) as { code: string }).code).toBe('csrf_refused');
    const csrf = ((await (await page.request.get('/auth/session')).json()) as { csrf_token: string }).csrf_token;
    const badOrigin = await page.request.post('/api/admin/accounts', { headers: { 'Content-Type': 'application/json', Origin: 'https://evil.example', 'X-CSRF-Token': csrf }, data: body });
    expect(badOrigin.status()).toBe(403);
    expect(((await badOrigin.json()) as { code: string }).code).toBe('origin_refused');
    const crossSite = await page.request.post('/api/admin/accounts', { headers: { 'Content-Type': 'application/json', Origin: origin, 'Sec-Fetch-Site': 'cross-site', 'X-CSRF-Token': csrf }, data: body });
    expect(crossSite.status()).toBe(403);
    // Nothing was created.
    const list = (await (await page.request.get('/api/admin/accounts')).json()) as { accounts: { display_name: string }[] };
    expect(list.accounts.some((a) => a.display_name === 'No CSRF')).toBe(false);
  });

  test('paths outside the allow-list are not relayed', async ({ page }) => {
    await signIn(page);
    // Raw request targets (no client-side URL normalisation).
    const cookie = (await page.context().cookies()).map((c) => `${c.name}=${c.value}`).join('; ');
    for (const path of ['/api/admin/devices/%2e%2e/accounts', '/api/admin/devices/../accounts', '/api/admin%2faccounts', '/api//admin/accounts']) {
      expect(await rawGet(path, cookie), path).toBe(404);
    }
    expect((await page.request.get('/api/books')).status()).toBe(404);
    const csrf = ((await (await page.request.get('/auth/session')).json()) as { csrf_token: string }).csrf_token;
    // Binding arbitrary certificates is deliberately not offered by the console.
    const bind = await page.request.post('/api/admin/devices', { headers: { 'Content-Type': 'application/json', Origin: origin, 'X-CSRF-Token': csrf }, data: '{}' });
    expect(bind.status()).toBe(405);
  });

  test('the session cookie is __Host-, Secure, HttpOnly and SameSite=Strict', async ({ page, context }) => {
    await signIn(page);
    const c = (await context.cookies()).find((x) => x.name === '__Host-neptone-console');
    expect(c).toBeTruthy();
    expect(c!.secure).toBe(true);
    expect(c!.httpOnly).toBe(true);
    expect(c!.sameSite).toBe('Strict');
    expect(c!.path).toBe('/');
    expect(await page.evaluate(() => document.cookie)).toBe('');
  });

  test('sign-out ends the session server-side', async ({ page }) => {
    await signIn(page);
    await page.getByRole('button', { name: 'Sign out' }).click();
    await expect(page.getByLabel('Bootstrap secret')).toBeVisible();
    expect((await page.request.get('/api/admin/status')).status()).toBe(401);
  });
});

function rawGet(path: string, cookie: string): Promise<number> {
  const u = new URL(origin);
  return new Promise((resolve, reject) => {
    const req = httpsRequest({ host: u.hostname, port: u.port, path, method: 'GET', headers: { Cookie: cookie }, servername: u.hostname }, (res) => {
      res.resume();
      resolve(res.statusCode ?? 0);
    });
    req.on('error', reject);
    req.end();
  });
}
