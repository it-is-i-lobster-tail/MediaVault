import { render, screen, within } from '@testing-library/react';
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
    const m = mockApi({ 'POST /core/v1/admin/edges/:edge_id/enrolment-code': { body: { code: 'NEW-CODE-2222', expires_at: Date.now() + 86400000 } } });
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
      'POST /core/v1/admin/edges/:edge_id/enrolment-code': { body: { code: 'NEW-CODE-3333', expires_at: Date.now() + 86400000 } },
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
});
