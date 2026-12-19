import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn } from '../test/mockApi';
import { Console } from './Console';
import { CLOCK_WARN_MS, objectUrlOk } from './Edge';

function open() {
  window.history.replaceState(null, '', '/admin/edge');
  return render(<Console />);
}

describe('objectUrlOk against the core objectURLOf (https, host, nothing after it, at most 255)', () => {
  const good = ['https://o.example.test', 'https://o.example.test/', 'https://O.Example.test', 'https://o.example.test:9000', 'https://[::1]:9000', 'https://10.0.0.5'];
  const bad = ['', 'o.example.test', 'http://o.example.test', 'https://', 'https:///', 'https://o.example.test//', 'https://o.example.test/a', 'https://o.example.test/?', 'https://o.example.test?x', 'https://o.example.test#', 'https://u@o.example.test', 'https://u:p@o.example.test', 'ftp://o.example.test', 'https://' + 'a'.repeat(250) + '.test'];
  for (const u of good) it(`accepts ${u}`, () => expect(objectUrlOk(u)).toBe(true));
  for (const u of bad) it(`rejects ${JSON.stringify(u)}`, () => expect(objectUrlOk(u)).toBe(false));
  it('rejects 256 characters and accepts 255', () => {
    expect(objectUrlOk('https://' + 'a'.repeat(255 - 'https://'.length - 5) + '.test')).toBe(true);
    expect(objectUrlOk('https://' + 'a'.repeat(256 - 'https://'.length - 5) + '.test')).toBe(false);
  });
});

describe('the Edge page, new rules', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  for (const [ms, warn] of [
    [CLOCK_WARN_MS + 1, true],
    [-(CLOCK_WARN_MS + 1), true],
    [-1, false],
    [1, false],
  ] as const) {
    it(`offset ${ms} ms ${warn ? 'warns' : 'does not warn'}`, async () => {
      const e = { ...fx.edge, status: { ...fx.edge.status!, clock_offset_ms: ms } };
      mockApi({ 'GET /core/v1/admin/edges': { body: { items: [e], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: e } });
      open();
      const clock = (await screen.findByText('Clock')).nextElementSibling as HTMLElement;
      await vi.waitFor(() => expect(clock.textContent).toMatch(/\d s/));
      expect(within(clock).queryByText('clock off') !== null).toBe(warn);
      expect(clock.textContent).toContain(ms > 0 ? 'edge ahead' : 'edge behind');
    });
  }

  it('an offset on a status with no clock field (older edge) reads "not measured yet"', async () => {
    const { clock_offset_ms: _drop, ...rest } = fx.edge.status!;
    void _drop;
    const e = { ...fx.edge, status: rest };
    mockApi({ 'GET /core/v1/admin/edges': { body: { items: [e], next_cursor: null } }, 'GET /core/v1/admin/edges/:edge_id': { body: e } });
    open();
    expect(await screen.findByText('not measured yet')).toBeTruthy();
  });

  it('a revoked edge plus Add edge: a create goes out, and edge_limit from a race is explained', async () => {
    const revoked = { ...fx.edge, state: 'revoked' as const };
    const m = mockApi({
      'GET /core/v1/admin/edges': { body: { items: [revoked], next_cursor: null } },
      'GET /core/v1/admin/edges/:edge_id': { body: revoked },
      'POST /core/v1/admin/edges': { status: 409, body: { type: 'about:blank', title: 'conflict', status: 409, code: 'edge_limit' } },
    });
    open();
    const form = (await screen.findByRole('heading', { name: 'Add edge' })).closest('section')!;
    await userEvent.type(within(form).getByLabelText('Name'), 'Second');
    await userEvent.type(within(form).getByLabelText('Objects URL'), 'https://second.example.test');
    await userEvent.click(within(form).getByRole('button', { name: 'Add edge' }));
    expect((await screen.findByRole('alert')).textContent).toContain('already has an edge');
    expect(m.find('POST', '/core/v1/admin/edges')).toHaveLength(1);
  });

  it('a bad objects URL in the rename form sends no PATCH and keeps the old value on screen', async () => {
    const m = mockApi();
    open();
    const url = await screen.findByLabelText('Objects URL');
    await userEvent.clear(url);
    await userEvent.type(url, 'https://o.example.test/path');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect((await screen.findByRole('alert')).textContent).toContain('must be https');
    expect(m.calls.filter((c) => c.method === 'PATCH')).toEqual([]);
  });

  it('a trailing slash is sent as typed and accepted', async () => {
    const m = mockApi({ 'PATCH /core/v1/admin/edges/:edge_id': { body: fx.edge } });
    open();
    const url = await screen.findByLabelText('Objects URL');
    await userEvent.clear(url);
    await userEvent.type(url, '  https://o.example.test/  ');
    await userEvent.click(screen.getByRole('button', { name: 'Save' }));
    await vi.waitFor(() => expect(m.calls.filter((c) => c.method === 'PATCH')).toHaveLength(1));
    expect((m.calls.find((c) => c.method === 'PATCH')!.body as { object_url: string }).object_url).toBe('https://o.example.test/');
  });

  it('a new code for a revoked edge sends the POST to the old id once and shows the code only after the answer', async () => {
    const revoked = { ...fx.edge, state: 'revoked' as const };
    const fresh = { ...fx.edge, id: '88888888-8888-4888-8888-888888888888', state: 'pending' as const };
    let list: Core['Edge'][] = [revoked];
    const m = mockApi({
      'GET /core/v1/admin/edges': () => ({ body: { items: list, next_cursor: null } }),
      'GET /core/v1/admin/edges/:edge_id': (c) => ({ body: c.path.endsWith(fresh.id) ? fresh : revoked }),
      'POST /core/v1/admin/edges/:edge_id/enrolment-code': () => {
        list = [fresh];
        return { body: { edge_id: fresh.id, code: 'REV-CODE-5555', expires_at: Date.now() + 86400000 } };
      },
    });
    open();
    await userEvent.click(await screen.findByRole('button', { name: 'New enrolment code' }));
    expect(screen.queryByText('REV-CODE-5555')).toBeNull();
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make code' }));
    expect(await screen.findByText('REV-CODE-5555')).toBeTruthy();
    expect(await screen.findByText('pending')).toBeTruthy();
    expect(screen.queryByText('revoked')).toBeNull();
    expect(m.find('POST', `/core/v1/admin/edges/${revoked.id}/enrolment-code`)).toHaveLength(1);
    expect(screen.queryByRole('button', { name: 'Add edge' })).toBeNull();
  });
});
