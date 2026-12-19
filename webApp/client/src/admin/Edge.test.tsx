import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn } from '../test/mockApi';
import { Console } from './Console';

const none = { body: { items: [], next_cursor: null } };
const created: Core['EdgeCreated'] = { edge: { ...fx.edge, state: 'pending', enrolled_at: null, last_seen_at: null, version: null, applied_revision: null, status: undefined }, code: 'ENROL-SECRET-1111', expires_at: Date.now() + 86400000 };

function open() {
  window.history.replaceState(null, '', '/admin/edge');
  return render(<Console />);
}

/** Every place the code must never reach. */
function leaks(code: string, logged: ReturnType<typeof vi.spyOn>[]): string[] {
  const where: string[] = [];
  const stores = { localStorage: window.localStorage, sessionStorage: window.sessionStorage };
  for (const [name, s] of Object.entries(stores)) {
    for (let i = 0; i < s.length; i++) if ((s.getItem(s.key(i)!) ?? '').includes(code) || s.key(i)!.includes(code)) where.push(name);
  }
  if (window.location.href.includes(code) || JSON.stringify(window.history.state ?? null).includes(code)) where.push('url');
  if (logged.some((spy) => JSON.stringify(spy.mock.calls).includes(code))) where.push('console');
  return where;
}

describe('the Edge page', () => {
  let logged: ReturnType<typeof vi.spyOn>[] = [];
  beforeEach(() => {
    configureSession('admin');
    signedIn();
    logged = (['log', 'info', 'warn', 'error', 'debug'] as const).map((m) => vi.spyOn(console, m));
  });
  afterEach(() => {
    logged.forEach((s) => s.mockRestore());
    window.localStorage.clear();
  });

  it('creates an edge, shows its code once and never again after a reload', async () => {
    let list: Core['Edge'][] = [];
    const m = mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'GET /core/v1/admin/edges/:edge_id': { body: created.edge },
      'POST /core/v1/admin/edges': () => {
        list = [created.edge];
        return { status: 201, body: created };
      },
    });
    const view = open();
    await userEvent.type(await screen.findByLabelText('Name'), 'Cabin');
    await userEvent.type(screen.getByLabelText('Objects URL'), 'https://objects.cabin.example.test');
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    expect(await screen.findByText(created.code)).toBeTruthy();
    expect(m.find('POST', '/core/v1/admin/edges')[0]!.body).toEqual({ name: 'Cabin', object_url: 'https://objects.cabin.example.test' });
    expect(await screen.findByText('pending')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add edge' })).toBeNull();
    expect(leaks(created.code, logged)).toEqual([]);

    view.unmount();
    open();
    expect(await screen.findByText('pending')).toBeTruthy();
    expect(screen.queryByText(created.code)).toBeNull();
    expect(document.body.textContent).not.toContain(created.code);
    expect(leaks(created.code, logged)).toEqual([]);
  });

  it('replaces the code with a new one', async () => {
    const m = mockApi({ 'POST /core/v1/admin/edges/:edge_id/enrolment-code': { body: { edge_id: fx.edge.id, code: 'NEW-CODE-2222', expires_at: Date.now() + 86400000 } } });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make code' }));
    expect(await screen.findByText('NEW-CODE-2222')).toBeTruthy();
    expect(m.find('POST', `/core/v1/admin/edges/${fx.edge.id}/enrolment-code`)).toHaveLength(1);
    expect(leaks('NEW-CODE-2222', logged)).toEqual([]);
  });

  it('a new code takes the place of the one shown after create', async () => {
    let list: Core['Edge'][] = [];
    mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'GET /core/v1/admin/edges/:edge_id': { body: created.edge },
      'POST /core/v1/admin/edges': () => {
        list = [created.edge];
        return { status: 201, body: created };
      },
      'POST /core/v1/admin/edges/:edge_id/enrolment-code': { body: { edge_id: fx.edge.id, code: 'NEW-CODE-3333', expires_at: Date.now() + 86400000 } },
    });
    open();
    await userEvent.type(await screen.findByLabelText('Name'), 'Cabin');
    await userEvent.type(screen.getByLabelText('Objects URL'), 'https://objects.cabin.example.test');
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    expect(await screen.findByText(created.code)).toBeTruthy();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make code' }));
    expect(await screen.findByText('NEW-CODE-3333')).toBeTruthy();
    expect(screen.queryByText(created.code)).toBeNull();
  });

  it('revokes and deletes the edge after the name is typed', async () => {
    let list = [fx.edge];
    const m = mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'DELETE /core/v1/admin/edges/:edge_id': () => {
        list = [];
        return { status: 204 };
      },
    });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke and delete' }));
    const dialog = screen.getByRole('alertdialog');
    const confirm = within(dialog).getByRole('button', { name: 'Revoke and delete' });
    expect((confirm as HTMLButtonElement).disabled).toBe(true);
    await userEvent.type(within(dialog).getByRole('textbox'), fx.edge.name);
    await userEvent.click(confirm);
    expect(await screen.findByText('No edge yet.')).toBeTruthy();
    expect(m.find('DELETE', `/core/v1/admin/edges/${fx.edge.id}`)).toHaveLength(1);
    expect(screen.getByRole('button', { name: 'Add edge' })).toBeTruthy();
  });

  it('renames the edge', async () => {
    const m = mockApi({ 'PATCH /core/v1/admin/edges/:edge_id': { body: { ...fx.edge, name: 'Lake' } } });
    open();
    const name = await screen.findByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Lake');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await vi.waitFor(() => expect(m.find('PATCH', `/core/v1/admin/edges/${fx.edge.id}`)).toHaveLength(1));
    expect(m.find('PATCH', `/core/v1/admin/edges/${fx.edge.id}`)[0]!.body).toEqual({ name: 'Lake', object_url: fx.edge.object_url });
  });

  it('says plainly when the server already has an edge', async () => {
    mockApi({
      'GET /core/v1/admin/edges': none,
      'POST /core/v1/admin/edges': { status: 409, body: { type: 'about:blank', title: 'conflict', status: 409, code: 'edge_limit' } },
    });
    open();
    await userEvent.type(await screen.findByLabelText('Name'), 'Cabin');
    await userEvent.type(screen.getByLabelText('Objects URL'), 'https://objects.cabin.example.test');
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    expect((await screen.findByRole('alert')).textContent).toContain('This server already has an edge');
  });

  it('shows syncing while the edge lags the policy, and not reporting after two minutes of silence', async () => {
    const lagging = { ...fx.edge, policy_revision: 5, applied_revision: 4, last_seen_at: Date.now() - 3 * 60 * 1000 };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [lagging], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: lagging } });
    open();
    expect(await screen.findByText('syncing')).toBeTruthy();
    expect(screen.getByText('not reporting')).toBeTruthy();
  });

  it('shows neither for an edge that is current and was seen just now', async () => {
    mockApi();
    open();
    expect(await screen.findByText('active')).toBeTruthy();
    expect(screen.queryByText('syncing')).toBeNull();
    expect(screen.queryByText('not reporting')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add edge' })).toBeNull();
  });
  const withOffset = (ms: number | null) => {
    const e = { ...fx.edge, status: { ...fx.edge.status!, clock_offset_ms: ms } };
    return { 'GET /core/v1/admin/edges': { body: { items: [e], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: e } };
  };
  for (const [ms, warn] of [
    [31000, true],
    [-31000, true],
    [30000, false],
    [-30000, false],
    [null, false],
  ] as const) {
    it(`${warn ? 'warns' : 'does not warn'} about a clock offset of ${ms}`, async () => {
      mockApi(withOffset(ms));
      open();
      const clock = (await screen.findByText('Clock')).nextElementSibling!;
      await vi.waitFor(() => expect(clock.textContent).toContain(ms === null ? 'not measured yet' : `${(ms / 1000).toFixed(1)} s`));
      expect(within(clock as HTMLElement).queryByText('clock off') !== null).toBe(warn);
    });
  }

  it('shows the cache panel for an active edge that has reported, and not for a pending one', async () => {
    mockApi();
    const { unmount } = open();
    expect(await screen.findByRole('heading', { name: 'Cache' })).toBeTruthy();
    expect(await screen.findByRole('meter', { name: 'hot use, all services' })).toBeTruthy();
    unmount();
    const pending = { ...fx.edge, state: 'pending' as const, enrolled_at: null, last_seen_at: null, applied_revision: null, status: undefined };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [pending], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: pending } });
    open();
    expect(await screen.findByText('pending')).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'Cache' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Purge hot cache' })).toBeNull();
  });

  /** A server whose purge raises the policy to revision 5, and which takes a save only at the current revision. */
  function purging() {
    let rev = fx.edgePolicy.revision;
    const policy = `/core/v1/admin/edges/${fx.edge.id}/policy`;
    return mockApi({
      [`GET ${policy}`]: () => ({ body: { ...fx.edgePolicy, revision: rev, purge_seq: fx.edgePolicy.purge_seq + rev - 4 } }),
      [`POST /core/v1/admin/edges/${fx.edge.id}/purge`]: () => {
        rev = 5;
        return { status: 202 };
      },
      [`PUT ${policy}`]: (c) => (c.headers.get('If-Match') === `"${rev}"` ? { body: { ...(c.body as Core['EdgePolicy']), revision: rev + 1 } } : { status: 412, body: { code: 'revision_mismatch', status: 412 } }),
    });
  }

  async function purge() {
    await userEvent.click(await screen.findByRole('button', { name: 'Purge hot cache' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    await screen.findByText('purge pending');
  }

  it('reloads the policy after a purge, so an unedited services form saves without a conflict', async () => {
    const m = purging();
    open();
    await purge();
    expect(await screen.findByText(/^Revision 5\./)).toBeTruthy();
    await userEvent.selectOptions(screen.getByLabelText('music mode'), 'off');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    expect(await screen.findByText('Saved as revision 6.')).toBeTruthy();
    const puts = m.find('PUT', `/core/v1/admin/edges/${fx.edge.id}/policy`);
    expect(puts.map((c) => c.headers.get('If-Match'))).toEqual(['"5"']);
    expect((puts[0]!.body as Core['EdgePolicy']).purge_seq).toBe(fx.edgePolicy.purge_seq + 1);
  });

  it('keeps unsaved services edits across a purge', async () => {
    const m = purging();
    open();
    await userEvent.selectOptions(await screen.findByLabelText('music mode'), 'off');
    await purge();
    await waitFor(() => expect(m.find('GET', `/core/v1/admin/edges/${fx.edge.id}/policy`)).toHaveLength(3));
    await new Promise((r) => setTimeout(r, 20));
    expect((screen.getByLabelText('music mode') as HTMLSelectElement).value).toBe('off');
    expect(screen.getByText(/^Revision 4\./)).toBeTruthy();
  });

  it('shows a failed new code or delete inside its dialog', async () => {
    mockApi({
      [`POST /core/v1/admin/edges/${fx.edge.id}/enrolment-code`]: { status: 500, body: { code: 'internal', title: 'Code refused', status: 500 } },
      [`DELETE /core/v1/admin/edges/${fx.edge.id}`]: { status: 500, body: { code: 'internal', title: 'Delete refused', status: 500 } },
    });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    let dialog = screen.getByRole('alertdialog');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Make code' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await userEvent.click(screen.getByRole('button', { name: 'Revoke and delete' }));
    dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByRole('textbox'), fx.edge.name);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke and delete' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
  });

  it('uses the new id the edge gets with a new enrolment code', async () => {
    const renewed = { ...fx.edge, id: '77777777-7777-4777-8777-777777777777', state: 'pending' as const };
    let list: Core['Edge'][] = [fx.edge];
    const m = mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'GET /core/v1/admin/edges/:edge_id': (c) => ({ body: c.path.endsWith(renewed.id) ? renewed : fx.edge }),
      'POST /core/v1/admin/edges/:edge_id/enrolment-code': () => {
        list = [renewed];
        return { body: { edge_id: renewed.id, code: 'NEW-CODE-4444', expires_at: Date.now() + 86400000 } };
      },
    });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make code' }));
    expect(await screen.findByText('NEW-CODE-4444')).toBeTruthy();
    expect(await screen.findByText('pending')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Revoke and delete' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByRole('textbox'), renewed.name);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke and delete' }));
    await vi.waitFor(() => expect(m.find('DELETE', `/core/v1/admin/edges/${renewed.id}`)).toHaveLength(1));
    expect(m.calls.filter((c) => c.method === 'DELETE' && c.path.endsWith(fx.edge.id))).toEqual([]);
  });

  it('shows an edge the server revoked plainly, with only delete and a new code', async () => {
    const revoked = { ...fx.edge, state: 'revoked' as const };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [revoked], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: revoked } });
    open();
    expect(await screen.findByText('revoked')).toBeTruthy();
    expect(screen.getByText(/old credential was reused/)).toBeTruthy();
    const card = screen.getByRole('heading', { name: revoked.name }).closest('section')!;
    expect(within(card).getAllByRole('button').map((b) => b.textContent)).toEqual(['New enrolment code', 'Revoke and delete']);
    expect(within(card).queryByLabelText('Name')).toBeNull();
    expect(screen.getByRole('button', { name: 'Add edge' })).toBeTruthy();
  });

  for (const bad of ['http://objects.cabin.example.test', 'https://objects.cabin.example.test/path', 'https://objects.cabin.example.test?x=1', 'https://objects.cabin.example.test#top', 'https://user@objects.cabin.example.test', 'objects.cabin.example.test']) {
    it(`refuses the objects URL ${bad} before sending`, async () => {
      const m = mockApi({ 'GET /core/v1/admin/edges': none });
      open();
      await userEvent.type(await screen.findByLabelText('Name'), 'Cabin');
      await userEvent.type(screen.getByLabelText('Objects URL'), bad);
      await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
      expect((await screen.findByRole('alert')).textContent).toContain('must be https');
      expect(m.find('POST', '/core/v1/admin/edges')).toEqual([]);
    });
  }

  it('says so when copying the code fails, and keeps the code on screen', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': { status: 201, body: created } });
    Object.defineProperty(navigator, 'clipboard', { value: { writeText: () => Promise.reject(new Error('denied')) }, configurable: true });
    open();
    await userEvent.type(await screen.findByLabelText('Name'), 'Cabin');
    await userEvent.type(screen.getByLabelText('Objects URL'), 'https://objects.cabin.example.test/');
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Copy code' }));
    expect(await screen.findByText(/Could not copy/)).toBeTruthy();
    expect(screen.getByText(created.code)).toBeTruthy();
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
  });
});
