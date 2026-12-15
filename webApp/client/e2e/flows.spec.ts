import { expect, test, type Page } from '@playwright/test';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { go, neptonePki, out, signIn, unique } from './helpers';

const require = createRequire(import.meta.url);

/** Decodes the rendered QR element with jsQR in a blank page (no app CSP). */
async function decodeQr(page: Page, png: Buffer): Promise<string | null> {
  const blank = await page.context().browser()!.newPage();
  try {
    await blank.goto('about:blank');
    await blank.addScriptTag({ path: require.resolve('jsqr/dist/jsQR.js') });
    return await blank.evaluate(async (b64) => {
      const img = new Image();
      img.src = `data:image/png;base64,${b64}`;
      await img.decode();
      const c = document.createElement('canvas');
      c.width = img.width;
      c.height = img.height;
      const g = c.getContext('2d')!;
      g.fillStyle = '#fff';
      g.fillRect(0, 0, c.width, c.height);
      g.drawImage(img, 0, 0);
      const d = g.getImageData(0, 0, c.width, c.height);
      // @ts-expect-error jsQR is a global from the injected script
      return (window.jsQR(d.data, c.width, c.height)?.data as string | undefined) ?? null;
    }, png.toString('base64'));
  } finally {
    await blank.close();
  }
}

test.describe.serial('operator flows against the compose stack', () => {
  const account = unique('e2e');
  const device = unique('e2e-phone');
  let page: Page;

  test.beforeAll(async ({ browser }) => {
    page = await browser.newPage();
    await signIn(page);
  });
  test.afterAll(async () => {
    await page.close();
  });

  test('dashboard shows live health from the API', async () => {
    await go(page, 'Dashboard');
    await expect(page.getByText('reachable')).toBeVisible();
    await expect(page.getByText('Issuing certificate', { exact: true })).toBeVisible();
  });

  test('create an account', async () => {
    await go(page, 'Accounts');
    const form = page.getByRole('form', { name: 'Create account' });
    await form.getByLabel('Display name').fill(`E2E ${account}`);
    await form.getByLabel('Account id (optional)').fill(account);
    await form.getByRole('button', { name: 'Create account' }).click();
    await expect(page.getByText(/It has no library access until you grant some/)).toBeVisible();
    await expect(page.getByRole('table', { name: 'Accounts' }).getByRole('link', { name: `E2E ${account}` })).toBeVisible();
  });

  test('grant a library', async () => {
    await go(page, 'Permissions');
    const box = page.getByRole('checkbox', { name: `E2E ${account} can use books-main` });
    await box.check();
    const row = page.getByRole('row').filter({ has: box });
    await row.getByRole('button', { name: 'Save' }).click();
    await expect(row.getByText('Saved')).toBeVisible();
    await page.reload();
    await expect(page.getByRole('checkbox', { name: `E2E ${account} can use books-main` })).toBeChecked();
  });

  test('enroll a device: QR code, redeem with neptone-pki, device appears, revoke it', async () => {
    await page.goto(`/devices?account=${account}`);
    const form = page.getByRole('form', { name: 'Start enrollment' });
    await expect(form.getByLabel('Account')).toHaveValue(account);
    await form.getByLabel('Device label').fill(device);
    await form.getByRole('button', { name: 'Start enrollment' }).click();

    const payload = await page.getByLabel(/Enrollment payload/).inputValue();
    expect(payload).toMatch(/^neptone:\/\/enroll\?/);
    await expect(page.locator('.countdown')).toHaveText(/^(10:00|9:[0-5]\d)$/);
    const qr = page.getByRole('img', { name: `Enrollment QR code for ${device}` });
    await expect(qr).toBeVisible();
    expect(await decodeQr(page, await qr.screenshot())).toBe(payload);
    // The countdown is live.
    const first = await page.locator('.countdown').textContent();
    await expect(page.locator('.countdown')).not.toHaveText(first!, { timeout: 3000 });

    const dir = mkdtempSync(join(tmpdir(), 'neptone-e2e-'));
    try {
      rmSync(dir, { recursive: true });
      neptonePki(['redeem', '-qr', payload, '-dir', dir, '-client-ca', join(out, 'listener-ca.pem')]);
      expect(readFileSync(join(dir, 'cert.pem'), 'utf8')).toContain('BEGIN CERTIFICATE');
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }

    await page.getByRole('button', { name: 'Done' }).click();
    const table = page.getByRole('table', { name: 'Devices' });
    const row = table.getByRole('row').filter({ hasText: `urn:neptone:device:${device}` });
    await expect(row).toBeVisible();
    await expect(row.getByText('enrollment')).toBeVisible();
    await expect(row.getByText('active')).toBeVisible();
    await expect(page.getByRole('table', { name: 'Enrollment codes' }).getByRole('row').filter({ hasText: device }).getByText('redeemed')).toBeVisible();

    await row.getByRole('button', { name: `Revoke ${device}` }).click();
    const dialog = page.getByRole('alertdialog', { name: `Revoke ${device}?` });
    const confirm = dialog.getByRole('button', { name: 'Revoke device' });
    await expect(confirm).toBeDisabled();
    await dialog.getByLabel(/to confirm/).fill(device);
    await confirm.click();
    await expect(row).toHaveCount(0);
    await page.getByLabel('Show revoked').check();
    await expect(table.getByRole('row').filter({ hasText: `urn:neptone:device:${device}` }).getByText('revoked')).toBeVisible();
  });

  test('trigger a scan (planned route: explained, not faked)', async () => {
    await go(page, 'Libraries');
    const section = page.getByRole('region', { name: 'books-main' });
    await expect(section.getByRole('table')).toBeVisible();
    await section.getByRole('button', { name: 'Scan now' }).click();
    await expect(section.getByText(/Scan queued|On-demand scans are not available on this server/)).toBeVisible();
  });

  test('removal approval is offline: the console says how', async () => {
    await go(page, 'Libraries');
    // The fixture stack has no pending removal; the screen must not offer an online approval.
    await expect(page.getByRole('button', { name: /approve/i })).toHaveCount(0);
  });

  test('subscribe a podcast source (planned route: explained, not faked)', async () => {
    await go(page, 'Podcasts');
    await expect(page.getByRole('table', { name: 'Podcast source diagnostics' })).toBeVisible();
    const form = page.getByRole('form', { name: 'Subscribe to a podcast' });
    await form.getByLabel('Source id').fill(unique('pod'));
    await form.getByLabel('Title').fill('E2E feed');
    await form.getByLabel('Mode').selectOption('public');
    await form.getByLabel('Feed URL').fill('https://example.org/feed.xml');
    await form.getByRole('button', { name: 'Subscribe' }).click();
    await expect(form.getByText(/Subscribed to E2E feed|Subscribing from the console is part of the API contract/)).toBeVisible();
  });

  test('search the audit log', async () => {
    await go(page, 'Audit');
    await page.getByRole('searchbox').fill(account);
    await page.getByRole('button', { name: 'Search' }).click();
    const table = page.getByRole('table', { name: 'Audit entries, newest first' });
    await expect(table.getByRole('row').filter({ hasText: account }).first()).toBeVisible();
    // Actions taken through the console are attributed to its own operator
    // account and to this browser session (X-Neptone-Console-Session).
    const tag = ((await (await page.request.get('/auth/session')).json()) as { session_tag: string }).session_tag;
    await expect(table.getByRole('row').filter({ hasText: account }).first()).toContainText('console');
    await expect(table.getByRole('row').filter({ hasText: account }).first()).toContainText(`session ${tag}`);
    await page.getByRole('searchbox').fill(tag);
    await page.getByRole('button', { name: 'Search' }).click();
    await expect(table.getByRole('row').filter({ hasText: account }).first()).toBeVisible();
    await page.getByRole('searchbox').fill('no-such-entry-zzz');
    await page.getByRole('button', { name: 'Search' }).click();
    await expect(page.getByText('No entries match.')).toBeVisible();
  });

  test('the console cannot lock itself out (UI and relay)', async () => {
    await go(page, 'Devices');
    const table = page.getByRole('table', { name: 'Devices' });
    const own = table.getByRole('row').filter({ hasText: 'urn:neptone:console:console' }).filter({ hasText: 'this console' });
    await expect(own).toBeVisible();
    await expect(own.getByRole('button', { name: /Revoke/ })).toHaveCount(0);
    const me = (await (await page.request.get('/api/me')).json()) as { account: { id: string }; device: { id: string } };
    const csrf = ((await (await page.request.get('/auth/session')).json()) as { csrf_token: string }).csrf_token;
    const headers = { 'Content-Type': 'application/json', Origin: new URL(page.url()).origin, 'X-CSRF-Token': csrf };
    for (const [method, path, data] of [
      ['PATCH', `/api/admin/accounts/${me.account.id}`, '{"disabled":true}'],
      ['PUT', `/api/admin/accounts/${me.account.id}/grants`, '{"libraries":[]}'],
      ['DELETE', `/api/admin/devices/${me.device.id}`, undefined],
    ] as const) {
      const r = await page.request.fetch(path, { method, headers, data });
      expect(r.status(), `${method} ${path}`).toBe(409);
      expect(((await r.json()) as { code: string }).code).toBe('self_lockout');
    }
    // The human operator is the last one who can recover the server.
    const op = await page.request.fetch('/api/admin/accounts/operator', { method: 'PATCH', headers, data: '{"disabled":true}' });
    expect(op.status()).toBe(409);
    expect(((await op.json()) as { code: string }).code).toBe('last_operator');
    expect((await page.request.get('/api/me')).status()).toBe(200);
  });

  test('security page: live certificates, device counts and the refusals above', async () => {
    await go(page, 'Security');
    const certs = page.getByRole('list', { name: 'Certificates' });
    const card = (title: string) => certs.getByRole('listitem').filter({ has: page.getByRole('heading', { name: new RegExp('^' + title.replace(/[()]/g, '\\$&')) }) });
    await expect(card('API server').getByText('ML-DSA-65').first()).toBeVisible();
    await expect(card('API server').getByText(/days? left|expired/)).toBeVisible();
    await expect(card('Server root')).toBeVisible();
    await expect(card('Operator root')).toBeVisible();
    await expect(card('Console (browser)').getByText('ECDSA P-384')).toBeVisible();
    await expect(card('Console (API client)').getByText('urn:neptone:console:console')).toBeVisible();
    await expect(page.getByText('Active devices', { exact: true })).toBeVisible();
    const events = page.getByRole('table', { name: 'Recent security events' });
    await expect(events.getByText('Last-operator change refused').first()).toBeVisible();
    await expect(events.getByText('Device revoked').first()).toBeVisible();
    const body = await page.locator('main').textContent();
    expect(body).not.toMatch(/BEGIN|PRIVATE KEY/);
  });

  test('system page: version, runtime, database ledger and configuration', async () => {
    await go(page, 'System');
    const stat = (label: string) => page.locator('.stat').filter({ has: page.locator('.stat-label', { hasText: new RegExp(`^${label}$`) }) }).locator('.stat-value');
    await expect(stat('Version')).toHaveText('0.3.0');
    await expect(stat('Go')).toHaveText(/^1\.27/);
    await expect(stat('Build')).not.toHaveText('');
    const ledger = page.getByRole('table', { name: 'Applied database migrations' });
    await expect(ledger.getByText('audit paging index and console session')).toBeVisible();
    await expect(page.getByRole('table', { name: 'Libraries and their media' }).getByRole('row')).not.toHaveCount(1);
    await expect(page.getByText('Server name', { exact: true })).toBeVisible();
  });
});
