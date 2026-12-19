import { ADMIN_EMAIL, expect, signInByEmail, test } from './lib';

test('the console asks for sign-in before anything else', async ({ page }) => {
  await page.goto('/admin/users');
  await expect(page.getByRole('heading', { name: 'MediaVault admin' })).toBeVisible();
  await expect(page.getByLabel('Email address')).toBeVisible();
  await expect(page.getByRole('navigation', { name: 'Sections' })).toHaveCount(0);
});

test('an admin signs in by email code and sees the users list', async ({ page }) => {
  await page.goto('/admin');
  await signInByEmail(page, ADMIN_EMAIL);
  await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Users' }).click();
  await expect(page).toHaveURL(/\/admin\/users$/);
  const users = page.getByRole('table', { name: 'Users' });
  await expect(users.getByRole('cell', { name: ADMIN_EMAIL, exact: true })).toBeVisible();
});

test('sign-out ends the session', async ({ page }) => {
  // What the console sends: its cookies, named by the session header.
  const me = async () => (await page.request.get('/core/v1/me', { headers: { 'X-MediaVault-Session': 'admin' } })).status();
  await page.goto('/admin');
  await signInByEmail(page, ADMIN_EMAIL);
  expect(await me()).toBe(200);
  await page.getByRole('button', { name: 'Sign out' }).click();
  await expect(page.getByText('You signed out of this browser.')).toBeVisible();
  // The server ended the session, not just the page.
  expect(await me()).toBe(401);
  await page.goto('/admin/users');
  await expect(page.getByLabel('Email address')).toBeVisible();
});
