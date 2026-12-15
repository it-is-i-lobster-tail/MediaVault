import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { AccountDetail, Accounts } from './Accounts';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Accounts', () => {
  it('lists accounts with role, state and libraries', async () => {
    signedIn();
    mockApi();
    render(<Accounts />);
    const row = (await screen.findByRole('link', { name: 'Alice' })).closest('tr')!;
    expect(within(row).getByText('enabled')).toBeTruthy();
    expect(within(row).getByText('books')).toBeTruthy();
    const bob = screen.getByRole('link', { name: 'Bob' }).closest('tr')!;
    expect(within(bob).getByText('disabled')).toBeTruthy();
    expect(within(bob).getByRole('button', { name: 'Enable' })).toBeTruthy();
    // Operators cannot be disabled from the console.
    const op = screen.getByRole('link', { name: 'Operator' }).closest('tr')!;
    expect(within(op).queryByRole('button')).toBeNull();
  });

  it('creates an account and validates the optional id', async () => {
    signedIn();
    const m = mockApi({ 'POST /api/admin/accounts': { status: 201, body: { account: { ...fx.alice, id: 'carol', display_name: 'Carol', libraries: [] } } } });
    render(<Accounts />);
    const form = screen.getByRole('form', { name: 'Create account' });
    const submit = within(form).getByRole('button', { name: 'Create account' });
    await userEvent.type(within(form).getByLabelText('Display name'), 'Carol');
    await userEvent.type(within(form).getByLabelText('Account id (optional)'), 'Bad Id');
    expect(submit).toHaveProperty('disabled', true);
    await userEvent.clear(within(form).getByLabelText('Account id (optional)'));
    await userEvent.type(within(form).getByLabelText('Account id (optional)'), 'carol');
    await userEvent.click(submit);
    expect(await screen.findByText(/It has no library access until you grant some/)).toBeTruthy();
    expect(m.find('POST', '/api/admin/accounts')[0]!.body).toEqual({ display_name: 'Carol', id: 'carol' });
  });

  it('shows a readable error for a duplicate account', async () => {
    signedIn();
    mockApi({ 'POST /api/admin/accounts': { status: 409, body: { code: 'account_exists' } } });
    render(<Accounts />);
    await userEvent.type(screen.getByLabelText('Display name'), 'Alice');
    await userEvent.click(screen.getByRole('button', { name: 'Create account' }));
    expect(await screen.findByText('An account with that id already exists.')).toBeTruthy();
  });

  it('disables only after confirmation, and enables directly', async () => {
    signedIn();
    const m = mockApi({ 'PATCH /api/admin/accounts/:id': (c) => ({ body: { account: { ...fx.alice, id: c.path.split('/').pop()!, disabled: (c.body as { disabled: boolean }).disabled } } }) });
    render(<Accounts />);
    const row = (await screen.findByRole('link', { name: 'Alice' })).closest('tr')!;
    await userEvent.click(within(row).getByRole('button', { name: 'Disable' }));
    const dialog = screen.getByRole('alertdialog');
    expect(dialog.textContent).toContain('refused immediately');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(m.find('PATCH', '/api/admin/accounts/alice')).toHaveLength(0);
    await userEvent.click(within(row).getByRole('button', { name: 'Disable' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Disable account' }));
    expect(m.find('PATCH', '/api/admin/accounts/alice')[0]!.body).toEqual({ disabled: true });
    const bob = screen.getByRole('link', { name: 'Bob' }).closest('tr')!;
    await userEvent.click(within(bob).getByRole('button', { name: 'Enable' }));
    expect(m.find('PATCH', '/api/admin/accounts/bob')[0]!.body).toEqual({ disabled: false });
  });

  it('closes the confirmation on Escape', async () => {
    signedIn();
    mockApi();
    render(<Accounts />);
    const row = (await screen.findByRole('link', { name: 'Alice' })).closest('tr')!;
    await userEvent.click(within(row).getByRole('button', { name: 'Disable' }));
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });

  it('shows an account with its devices, grants and enrollments', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/accounts/alice': { body: { account: fx.alice, devices: [fx.phone] } } });
    render(<AccountDetail id="alice" />);
    const h1 = await screen.findByRole('heading', { level: 1, name: 'Alice' });
    expect(h1.querySelector('bdi')?.textContent).toBe('Alice');
    expect(screen.getAllByText('urn:neptone:device:alice-phone').length).toBeGreaterThan(0);
    expect(screen.getByRole('link', { name: 'Enroll a device' }).getAttribute('href')).toBe('/devices?account=alice');
    expect(await screen.findByText('alice-laptop')).toBeTruthy();
  });

  it('never offers to disable the console\'s own account', async () => {
    signedIn();
    const consoleAcct = { ...fx.alice, id: 'console', display_name: 'Console', role: 'listener' as const };
    mockApi({ 'GET /api/admin/accounts': { body: { accounts: [fx.alice, consoleAcct] } } });
    render(<Accounts />);
    const row = (await screen.findByText('this console')).closest('tr')!;
    expect(within(row).queryByRole('button', { name: 'Disable' })).toBeNull();
    const alice = screen.getByRole('link', { name: 'Alice' }).closest('tr')!;
    expect(within(alice).getByRole('button', { name: 'Disable' })).toBeTruthy();
  });
});
