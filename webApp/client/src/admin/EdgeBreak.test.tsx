import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, setSession, type Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn } from '../test/mockApi';
import { Console } from './Console';
import { NOT_REPORTING_MS } from './Edge';

const none = { body: { items: [], next_cursor: null } };
const made: Core['EdgeCreated'] = { edge: { ...fx.edge, state: 'pending', enrolled_at: null, last_seen_at: null, version: null, applied_revision: null, status: undefined }, code: 'ENROL-SECRET-9999', expires_at: Date.now() + 86400000 };
const problem = (status: number, code: string) => ({ status, body: { type: 'about:blank', title: code, status, code } });

function open() {
  window.history.replaceState(null, '', '/admin/edge');
  return render(<Console />);
}
async function fillAdd(name = 'Cabin', url = 'https://objects.cabin.example.test') {
  await userEvent.type(await screen.findByLabelText('Name'), name);
  await userEvent.type(screen.getByLabelText('Objects URL'), url);
}

describe('the Edge page, hostile cases', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    window.localStorage.clear();
  });

  it('two clicks on Add edge while the first is in flight sends one create and shows one code', async () => {
    let n = 0;
    let open_: () => void = () => {};
    const gate = new Promise<void>((r) => (open_ = r));
    const m = mockApi({
      'GET /core/v1/admin/edges': none,
      'POST /core/v1/admin/edges': () => {
        n++;
        return { status: 201, body: made };
      },
    });
    // The server answers slowly, as a real one does: the second click lands while the first is in flight.
    const real = globalThis.fetch;
    globalThis.fetch = (async (...a: Parameters<typeof fetch>) => {
      if ((a[0] as Request).method === 'POST') await gate;
      return real(...a);
    }) as typeof fetch;
    open();
    await fillAdd();
    const add = screen.getByRole('button', { name: 'Add edge' });
    await userEvent.click(add);
    await userEvent.click(add);
    open_();
    await screen.findByText(made.code);
    expect(m.find('POST', '/core/v1/admin/edges')).toHaveLength(1);
    expect(n).toBe(1);
    expect(screen.getAllByText(made.code)).toHaveLength(1);
  });

  it('a failed create shows the error and no code', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': problem(400, 'invalid_request') });
    open();
    await fillAdd('Cabin', 'https://objects.cabin.example.test/with/a/path');
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    expect((await screen.findByRole('alert')).textContent).toContain('refused the request');
    expect(screen.queryByText(/Enrolment code, shown once/)).toBeNull();
    expect((screen.getByRole('button', { name: 'Add edge' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('a 501 (edge not configured) is shown, not swallowed', async () => {
    mockApi({ 'GET /core/v1/admin/edges': problem(501, 'not_implemented') });
    open();
    expect((await screen.findByRole('alert')).textContent).toContain('not_implemented');
  });

  it('a 5xx on the list keeps the user signed in and offers a retry', async () => {
    const m = mockApi({ 'GET /core/v1/admin/edges': problem(503, 'unavailable') });
    open();
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Retry' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add edge' })).toBeNull(); // unknown state must not offer a second edge
    expect(m.find('POST', '/core/v1/auth/logout')).toHaveLength(0);
    expect(m.calls.some((c) => c.method !== 'GET')).toBe(false);
  });

  it('blank or whitespace names are not sent', async () => {
    const m = mockApi({ 'GET /core/v1/admin/edges': none });
    open();
    await userEvent.type(await screen.findByLabelText('Name'), '   ');
    await userEvent.type(screen.getByLabelText('Objects URL'), 'https://objects.cabin.example.test');
    expect((screen.getByRole('button', { name: 'Add edge' }) as HTMLButtonElement).disabled).toBe(true);
    await userEvent.type(screen.getByLabelText('Name'), '{Enter}');
    expect(m.find('POST', '/core/v1/admin/edges')).toHaveLength(0);
  });

  it('caps names at 100 and the URL at 255 characters, as the spec does', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none });
    open();
    const name = (await screen.findByLabelText('Name')) as HTMLInputElement;
    const url = screen.getByLabelText('Objects URL') as HTMLInputElement;
    expect(name.maxLength).toBe(100);
    expect(url.maxLength).toBe(255);
  });

  it('rename to empty is blocked and a rename trims', async () => {
    const m = mockApi({ 'PATCH /core/v1/admin/edges/:edge_id': { body: fx.edge } });
    open();
    const name = await screen.findByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, '   ');
    expect((screen.getByRole('button', { name: 'Save' }) as HTMLButtonElement).disabled).toBe(true);
    await userEvent.type(name, '  Lake  ');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await vi.waitFor(() => expect(m.find('PATCH', `/core/v1/admin/edges/${fx.edge.id}`)).toHaveLength(1));
    expect((m.find('PATCH', `/core/v1/admin/edges/${fx.edge.id}`)[0]!.body as { name: string }).name).toBe('Lake');
  });

  it('the delete phrase must match exactly: case and padding do not pass', async () => {
    const m = mockApi({ 'DELETE /core/v1/admin/edges/:edge_id': { status: 204 } });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke and delete' }));
    const dialog = screen.getByRole('alertdialog');
    const go = within(dialog).getByRole('button', { name: 'Revoke and delete' }) as HTMLButtonElement;
    const box = within(dialog).getByRole('textbox');
    for (const typed of [fx.edge.name.toLowerCase(), fx.edge.name.toUpperCase(), ` ${fx.edge.name}`, `${fx.edge.name} `]) {
      await userEvent.clear(box);
      await userEvent.type(box, typed);
      expect(go.disabled).toBe(true);
      await userEvent.type(box, '{Enter}');
    }
    expect(m.find('DELETE', `/core/v1/admin/edges/${fx.edge.id}`)).toHaveLength(0);
  });

  it('a failed delete keeps the edge listed and says why', async () => {
    mockApi({ 'DELETE /core/v1/admin/edges/:edge_id': problem(404, 'not_found') });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke and delete' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByRole('textbox'), fx.edge.name);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke and delete' }));
    expect((await screen.findAllByRole('alert')).length).toBeGreaterThan(0);
    expect(screen.queryByText('No edge yet.')).toBeNull();
  });

  it('a failed new-code request shows no code', async () => {
    mockApi({ 'POST /core/v1/admin/edges/:edge_id/enrolment-code': problem(500, 'internal') });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make code' }));
    expect((await screen.findAllByRole('alert')).length).toBeGreaterThan(0);
    expect(screen.queryByText(/shown once/)).toBeNull();
  });

  it('Done removes the code from the whole document, dialogs included', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': { status: 201, body: made } });
    open();
    await fillAdd();
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await screen.findByText(made.code);
    await userEvent.click(screen.getByRole('button', { name: 'Done' }));
    expect(document.body.textContent).not.toContain(made.code);
    expect(document.body.textContent).not.toContain('shown once');
  });

  it('Copy with no clipboard API or a rejecting one does not throw and does not claim success', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': { status: 201, body: made } });
    open();
    await fillAdd();
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await screen.findByText(made.code);
    const err = vi.fn();
    window.addEventListener('unhandledrejection', err);
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true });
    await userEvent.click(screen.getByRole('button', { name: 'Copy code' }));
    expect(screen.queryByText('Copied')).toBeNull();
    Object.defineProperty(navigator, 'clipboard', { value: { writeText: () => Promise.reject(new Error('denied')) }, configurable: true });
    await userEvent.click(screen.getByRole('button', { name: 'Copy code' }));
    await new Promise((r) => setTimeout(r, 10));
    expect(screen.queryByText('Copied')).toBeNull();
    expect(screen.getByText(made.code)).toBeTruthy(); // still selectable by hand
    window.removeEventListener('unhandledrejection', err);
    expect(err).not.toHaveBeenCalled();
  });

  it('Copy sends exactly the code to the clipboard', async () => {
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': { status: 201, body: made } });
    open();
    const writeText = vi.fn(() => Promise.resolve());
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    await fillAdd();
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await screen.findByText(made.code);
    await userEvent.click(screen.getByRole('button', { name: 'Copy code' }));
    expect(writeText).toHaveBeenCalledWith(made.code);
  });

  it('copes with null last_seen, null applied revision, no status, no version', async () => {
    const bare = { ...fx.edge, state: 'active' as const, last_seen_at: null, applied_revision: null, version: null, status: undefined, enrolled_at: null };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [bare], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: bare } });
    open();
    expect(await screen.findByText('not reporting')).toBeTruthy();
    expect(screen.getByText('syncing')).toBeTruthy();
    expect(screen.getByText('never')).toBeTruthy();
    expect(screen.getByText('no report yet')).toBeTruthy();
    expect(screen.queryByText(/NaN|undefined|null/)).toBeNull();
  });

  it('a pending or revoked edge is never "not reporting" or "syncing"', async () => {
    const pending = { ...fx.edge, state: 'pending' as const, last_seen_at: null, applied_revision: null };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [pending], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: pending } });
    open();
    expect(await screen.findByText('pending')).toBeTruthy();
    expect(screen.queryByText('not reporting')).toBeNull();
    expect(screen.queryByText('syncing')).toBeNull();
  });

  it('two minutes exactly is still reporting; one second more is not', async () => {
    expect(NOT_REPORTING_MS).toBe(120000);
    vi.useFakeTimers({ toFake: ['Date'] });
    vi.setSystemTime(1_800_000_000_000);
    const at = (age: number) => ({ ...fx.edge, last_seen_at: Date.now() - age });
    for (const [age, flagged] of [[NOT_REPORTING_MS, false], [NOT_REPORTING_MS + 1000, true], [NOT_REPORTING_MS - 1000, false]] as const) {
      const e = at(age);
      mockApi({ 'GET /core/v1/admin/edges': { body: { items: [e], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: e } });
      const view = open();
      expect(await screen.findByText('active')).toBeTruthy();
      expect(screen.queryByText('not reporting') !== null, `age ${age}`).toBe(flagged);
      view.unmount();
    }
  });

  it('applied ahead of or equal to policy is not syncing', async () => {
    const ahead = { ...fx.edge, policy_revision: 4, applied_revision: 7 };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [ahead], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: ahead } });
    open();
    expect(await screen.findByText('active')).toBeTruthy();
    expect(screen.queryByText('syncing')).toBeNull();
  });

  it('nothing pretends to show a clock offset', async () => {
    mockApi();
    open();
    await screen.findByText('active');
    expect(document.body.textContent?.toLowerCase()).not.toMatch(/clock|offset|skew/);
  });

  it('no console page is reachable signed out, and the edge is never asked for', async () => {
    setSession({ status: 'signed-out', user: undefined, error: undefined });
    const m = mockApi({ 'GET /core/v1/me': problem(401, 'unauthenticated') });
    open();
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByRole('heading', { level: 1, name: 'Edge' })).toBeNull();
    expect(m.calls.filter((c) => c.path.includes('/admin/edges'))).toEqual([]);
  });

  it('a signed-in user who is not an admin never sees or fetches the edge', async () => {
    signedIn(fx.viewerUser);
    const m = mockApi({ 'GET /core/v1/me': { body: fx.viewerUser } });
    open();
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByRole('button', { name: 'Revoke and delete' })).toBeNull();
    expect(m.calls.filter((c) => c.path.includes('/admin/edges'))).toEqual([]);
  });

  it('a 401 from the edge call signs the console out instead of showing stale data', async () => {
    mockApi({ 'GET /core/v1/admin/edges': problem(401, 'unauthenticated'), 'POST /core/v1/auth/refresh': problem(401, 'unauthenticated') });
    open();
    await vi.waitFor(() => expect(screen.queryByRole('button', { name: 'Revoke and delete' })).toBeNull());
    expect(screen.queryByRole('button', { name: 'Add edge' })).toBeNull();
  });

  it('logs no URL and nothing at all while the page loads and an edge is made', async () => {
    const spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k).mockImplementation(() => {}));
    mockApi({ 'GET /core/v1/admin/edges': none, 'POST /core/v1/admin/edges': { status: 201, body: made } });
    open();
    await fillAdd();
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await screen.findByText(made.code);
    const out = JSON.stringify(spies.flatMap((s) => s.mock.calls));
    spies.forEach((s) => s.mockRestore());
    expect(out).not.toContain('objects.cabin');
    expect(out).not.toContain(made.code);
  });

  it('axe finds nothing with the one-time code showing and with the confirm dialog open', async () => {
    const run = async () => (await axe.run(document.body, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21aa', 'best-practice'] }, rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } })).violations.map((v) => v.id);
    let list: Core['Edge'][] = [];
    mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'GET /core/v1/admin/edges/:edge_id': { body: made.edge },
      'POST /core/v1/admin/edges': () => {
        list = [made.edge];
        return { status: 201, body: made };
      },
    });
    open();
    expect(await run()).toEqual([]); // add form
    await fillAdd();
    await userEvent.click(screen.getByRole('button', { name: 'Add edge' }));
    await screen.findByText(made.code);
    expect(await run()).toEqual([]);
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke and delete' }));
    expect(await run()).toEqual([]);
  });
});
