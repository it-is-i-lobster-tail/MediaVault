import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { Permissions } from './Permissions';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Permissions', () => {
  it('shows a grid of listener accounts against libraries', async () => {
    signedIn();
    mockApi();
    render(<Permissions />);
    const box = await screen.findByRole('checkbox', { name: 'Alice can use books' });
    expect(box).toHaveProperty('checked', true);
    expect(screen.getByRole('checkbox', { name: 'Alice can use music' })).toHaveProperty('checked', false);
    expect(screen.getByRole('checkbox', { name: 'Bob can use books' })).toHaveProperty('checked', false);
    expect(screen.queryByRole('checkbox', { name: /Operator/ })).toBeNull();
  });

  it('saves the full grant set and only when something changed', async () => {
    signedIn();
    const m = mockApi({ 'PUT /api/admin/accounts/alice/grants': { body: { account: { ...fx.alice, libraries: ['books', 'music'] } } } });
    render(<Permissions />);
    await screen.findByRole('checkbox', { name: 'Alice can use music' });
    const [saveAlice] = screen.getAllByRole('button', { name: 'Save' });
    expect(saveAlice).toHaveProperty('disabled', true);
    await userEvent.click(screen.getByRole('checkbox', { name: 'Alice can use music' }));
    expect(saveAlice).toHaveProperty('disabled', false);
    await userEvent.click(saveAlice!);
    const put = m.find('PUT', '/api/admin/accounts/alice/grants');
    expect(put).toHaveLength(1);
    expect(put[0]!.body).toEqual({ libraries: ['books', 'music'] });
    expect(put[0]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
  });

  it('can remove every grant', async () => {
    signedIn();
    const m = mockApi({ 'PUT /api/admin/accounts/alice/grants': { body: { account: { ...fx.alice, libraries: [] } } } });
    render(<Permissions />);
    await userEvent.click(await screen.findByRole('checkbox', { name: 'Alice can use books' }));
    await userEvent.click(screen.getAllByRole('button', { name: 'Save' })[0]!);
    expect(m.find('PUT', '/api/admin/accounts/alice/grants')[0]!.body).toEqual({ libraries: [] });
  });
});
