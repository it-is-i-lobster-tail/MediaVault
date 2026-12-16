import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { Audit } from './Audit';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Audit', () => {
  it('lists entries newest first', async () => {
    signedIn();
    mockApi();
    render(<Audit />);
    const table = await screen.findByRole('table', { name: 'Audit entries, newest first' });
    const rows = within(table).getAllByRole('row').slice(1);
    expect(rows[0]!.textContent).toContain('account.create');
    expect(rows[1]!.textContent).toContain('device.revoke');
    expect(screen.getByText('2 entries')).toBeTruthy();
    // The browser session that made a change is shown (and searchable).
    expect(rows[0]!.textContent).toContain('session abcd1234abcd1234');
    expect(rows[1]!.textContent).not.toContain('session');
    expect(within(rows[0]!).getByText('alice').tagName).toBe('BDI');
  });

  it('searches with q', async () => {
    signedIn();
    const m = mockApi({ 'GET /api/admin/audit': (c) => ({ body: c.query.get('q') ? { entries: [fx.audit.entries[1]], next_cursor: '' } : fx.audit }) });
    render(<Audit />);
    await screen.findByText('2 entries');
    await userEvent.type(screen.getByRole('searchbox'), 'revoke{Enter}');
    expect(await screen.findByText('1 entry matching “revoke”')).toBeTruthy();
    expect(m.calls.pop()!.query.get('q')).toBe('revoke');
  });

  it('pages with the cursor', async () => {
    signedIn();
    const m = mockApi({
      'GET /api/admin/audit': (c) =>
        c.query.get('cursor') ? { body: { entries: [{ ...fx.audit.entries[1]!, id: 'e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3e3', operation: 'grants.set' }], next_cursor: '' } } : { body: { ...fx.audit, next_cursor: 'Y3Vyc29y' } },
    });
    render(<Audit />);
    expect(await screen.findByText('2+ entries')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByText('grants.set')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.calls.pop()!.query.get('cursor')).toBe('Y3Vyc29y');
  });

  it('says when nothing matches', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/audit': { body: { entries: [], next_cursor: '' } } });
    render(<Audit />);
    await userEvent.type(await screen.findByRole('searchbox'), 'zzz{Enter}');
    expect(await screen.findByText('No entries match.')).toBeTruthy();
  });

  it('shows the not-available state on servers without the audit route', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/audit': { status: 404, body: { code: 'not_found' } } });
    render(<Audit />);
    expect(await screen.findByText(/The audit log is part of the API contract/)).toBeTruthy();
  });
});
