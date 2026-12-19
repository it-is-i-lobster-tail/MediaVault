import type { Page } from '@playwright/test';
import type { components } from '../client/src/api/video';
import { expect, sharingFilm, sharingLibrary, sharingOwner, sharingRecipient, signInByEmail, test } from './lib';

const headers = { 'X-MediaVault-Session': 'app' };

function response(page: Page, method: string, path: string) {
  return page.waitForResponse((r) => r.request().method() === method && new URL(r.url()).pathname === path);
}

async function playableTitle(page: Page) {
  await expect(page.getByRole('heading', { name: sharingFilm })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Play', exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: /download/i })).toHaveCount(0);
  await expect(page.getByRole('link', { name: /download/i })).toHaveCount(0);
  await expect(page.locator('a[download]')).toHaveCount(0);
}

async function libraries(page: Page) {
  const loaded = response(page, 'GET', '/api/v1/libraries');
  await page.goto('/video');
  expect((await loaded).status()).toBe(200);
  return page.getByRole('link', { name: sharingLibrary, exact: true });
}

async function noLibraries(page: Page) {
  const library = await libraries(page);
  await expect(page.getByText('You have no video libraries.')).toBeVisible();
  await expect(library).toHaveCount(0);
}

test('a non-admin owner shares a library, narrows downloads and revokes access', async ({ browser, baseURL, page: recipient }) => {
  const context = await browser.newContext({ baseURL });
  try {
    const owner = await context.newPage();
    await owner.goto('/');
    await signInByEmail(owner, sharingOwner.email);
    const me = await owner.request.get('/core/v1/me', { headers });
    expect(me.status()).toBe(200);
    expect((await me.json()).is_admin).toBe(false);
    await (await libraries(owner)).click();
    await expect(owner.getByRole('link', { name: sharingFilm })).toBeVisible();

    await recipient.goto('/');
    await signInByEmail(recipient, sharingRecipient.email);
    await noLibraries(recipient);

    const dialog = owner.getByRole('alertdialog');
    await owner.getByRole('button', { name: 'Share…' }).click();
    await dialog.getByRole('combobox', { name: 'User' }).selectOption({ label: sharingRecipient.display_name });
    await dialog.getByRole('radio', { name: 'View and download' }).check();
    const created = response(owner, 'POST', '/core/v1/shares');
    await dialog.getByRole('button', { name: 'Share', exact: true }).click();
    const share = await created;
    expect(share.status()).toBe(201);
    const sharePath = `/core/v1/shares/${(await share.json()).id}`;
    await expect(owner.getByRole('cell', { name: 'View and download' })).toBeVisible();

    await (await libraries(recipient)).click();
    const film = recipient.getByRole('link', { name: sharingFilm });
    await expect(film).toBeVisible();
    const itemPath = (await film.getAttribute('href'))!.replace('/video/items/', '/api/v1/items/');
    const opened = response(recipient, 'GET', itemPath);
    await film.click();
    const item = await opened;
    expect(item.status()).toBe(200);
    await playableTitle(recipient);

    // The web app never offers downloads. Prove the same request works
    // for this recipient before testing how narrower access rejects it.
    const data: components['schemas']['DownloadRequest'] = {
      item_id: (await item.json()).id,
      level: 'highest',
      capabilities: { video_codecs: ['h264'], max_width: 1920, max_height: 1080, audio_codecs: ['aac'], max_audio_channels: 2 },
    };
    const requestDownload = () => recipient.request.post('/api/v1/downloads', { headers, data });
    expect((await requestDownload()).status()).toBe(201);

    await owner.getByRole('button', { name: `Change the share with ${sharingRecipient.display_name}` }).click();
    await dialog.getByRole('radio', { name: 'View only' }).check();
    const changed = response(owner, 'PATCH', sharePath);
    await dialog.getByRole('button', { name: 'Save' }).click();
    expect((await changed).status()).toBe(200);
    await expect(owner.getByRole('cell', { name: 'View only' })).toBeVisible();

    const refreshed = response(recipient, 'GET', itemPath);
    await recipient.reload();
    expect((await refreshed).status()).toBe(200);
    await playableTitle(recipient);
    const denied = await requestDownload();
    expect(denied.status()).toBe(403);
    expect((await denied.json()).code).toBe('downloads_not_permitted');

    await owner.getByRole('button', { name: `Revoke the share with ${sharingRecipient.display_name}` }).click();
    const revoked = response(owner, 'DELETE', sharePath);
    await dialog.getByRole('button', { name: 'Revoke' }).click();
    expect((await revoked).status()).toBe(204);
    await expect(owner.getByText('Not shared with anyone.')).toBeVisible();
    await noLibraries(recipient);
    expect((await recipient.request.get(itemPath, { headers })).status()).toBe(404);
    expect((await requestDownload()).status()).toBe(404);
  } finally {
    await context.close();
  }
});
