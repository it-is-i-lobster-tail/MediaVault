// The paged lists as a person meets them: three pages of 100 or 200 rows
// by cursor, the last row reachable, no page read twice, a failed page two
// beside page one. (The hook alone is in hooks.test.ts.)
import { act, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { describe, expect, it, vi } from 'vitest';
import { Console } from './admin/Console';
import { Site } from './app/Site';
import { configureSession } from './api/client';
import { usePaged } from './hooks';
import { mockApi, signedIn } from './test/mockApi';

const cursorOf = (c: { query: URLSearchParams }) => c.query.get('cursor') ?? '';
const row = (n: number) => ({ id: `${n}`.padStart(32, '0'), title: `Album ${n}`, album_artist: { id: 'b'.repeat(32), name: 'Artist' }, year: 2000, track_count: 1 });
const albumPages: Record<string, { albums: unknown[]; next_cursor: string }> = {
  '': { albums: [row(1), row(2)], next_cursor: 'p2' },
  p2: { albums: [row(3), row(4)], next_cursor: 'p3' },
  p3: { albums: [row(5)], next_cursor: '' },
};
const open = (path: string) => {
  window.history.replaceState(null, '', path);
  return render(<Site />);
};

describe('a three-page list in the app', () => {
  it('reaches the last row, one request a page, and says nothing more to load', async () => {
    const m = mockApi({ 'GET /v1/albums': (c) => ({ body: albumPages[cursorOf(c)] }) });
    open('/music');
    expect(await screen.findByRole('link', { name: 'Album 2' })).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('link', { name: 'Album 4' })).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('link', { name: 'Album 5' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(screen.getAllByRole('link', { name: /^Album \d$/ })).toHaveLength(5);
    expect(m.find('GET', '/v1/albums').map(cursorOf)).toEqual(['', 'p2', 'p3']);
    // The route's own page size, under the spec's maximum of 100.
    expect(m.find('GET', '/v1/albums').every((c) => c.query.get('limit') === '100')).toBe(true);
  });

  it('two quick clicks on Load more read one page once', async () => {
    const m = mockApi({ 'GET /v1/albums': (c) => ({ body: albumPages[cursorOf(c)] }) });
    open('/music');
    const more = await screen.findByRole('button', { name: 'Load more' });
    await userEvent.dblClick(more);
    expect(await screen.findByRole('link', { name: 'Album 4' })).toBeTruthy();
    expect(m.find('GET', '/v1/albums').map(cursorOf).filter((c) => c === 'p2')).toHaveLength(1);
    expect(screen.getAllByRole('link', { name: 'Album 3' })).toHaveLength(1);
  });

  it('an error on page two leaves page one on screen and Load more can try again', async () => {
    let fail = true;
    mockApi({ 'GET /v1/albums': (c) => (cursorOf(c) === 'p2' && fail ? { status: 500, body: { code: 'internal', title: 'broken', status: 500 } } : { body: albumPages[cursorOf(c)] }) });
    open('/music');
    await userEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Album 1' })).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Album 2' })).toBeTruthy();
    fail = false;
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('link', { name: 'Album 4' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });
});

describe('a three-page list in the console', () => {
  it('reaches the last user', async () => {
    configureSession('admin');
    signedIn();
    const user = (n: number) => ({ ...{ id: `${n}`.padStart(8, '0') + '-1111-4111-8111-111111111111', display_name: `User ${n}`, is_admin: false, all_libraries: false, may_download: true, disabled: false, library_ids: [], identities: [], created_at: 1, updated_at: 1 } });
    const pages: Record<string, unknown> = { '': { items: [user(1)], next_cursor: 'x' }, x: { items: [user(2)], next_cursor: 'y' }, y: { items: [user(3)], next_cursor: null } };
    const m = mockApi({ 'GET /api/v1/admin/users': (c) => ({ body: pages[cursorOf(c)] }) });
    window.history.replaceState(null, '', '/admin/users');
    render(<Console />);
    const table = await screen.findByRole('table', { name: 'Users' });
    expect(within(table).getByText('User 1')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('User 2');
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('User 3');
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.find('GET', '/api/v1/admin/users').map((c) => c.query.get('limit'))).toEqual(['200', '200', '200']);
  });

  it('the audit log reaches its last entry, 50 a page', async () => {
    configureSession('admin');
    signedIn();
    const e = (n: number) => ({ id: `${n}`.padStart(32, '0'), actor: `actor${n}`, operation: 'x.y', target: 't', created_at: '2026-12-01T10:00:00Z' });
    const pages: Record<string, unknown> = { '': { entries: [e(1)], next_cursor: 'x' }, x: { entries: [e(2)], next_cursor: 'y' }, y: { entries: [e(3)], next_cursor: '' } };
    const m = mockApi({ 'GET /v1/admin/audit': (c) => ({ body: pages[cursorOf(c)] }) });
    window.history.replaceState(null, '', '/admin/audit');
    render(<Console />);
    await screen.findByText('actor1');
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('actor2');
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('actor3');
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.find('GET', '/v1/admin/audit').every((c) => c.query.get('limit') === '50')).toBe(true);
  });
});

describe('usePaged answers that arrive late', () => {
  type P = { items: string[]; next_cursor: string | null };
  const later = () => {
    let release: (p: P) => void = () => {};
    const promise = new Promise<P>((r) => (release = r));
    return { promise, release };
  };

  it('a first page of an old scope that arrives after the scope changed is dropped', async () => {
    const old = later();
    const fetchPage = vi.fn(() => (fetchPage.mock.calls.length === 1 ? old.promise : Promise.resolve<P>({ items: ['new'], next_cursor: null })));
    const { result, rerender } = renderHook(({ scope }) => usePaged(fetchPage, (p) => p.items, [scope]), { initialProps: { scope: 'a' } });
    rerender({ scope: 'b' });
    await waitFor(() => expect(result.current.items).toEqual(['new']));
    await act(async () => old.release({ items: ['old'], next_cursor: 'o2' }));
    expect(result.current.items).toEqual(['new']);
    expect(result.current.hasMore).toBe(false);
  });

  it('a next page of an old scope that arrives after the scope changed is dropped', async () => {
    const lateNext = later();
    const fetchPage = vi.fn((cursor?: string) => (cursor === 'o2' ? lateNext.promise : Promise.resolve<P>({ items: [fetchPage.mock.calls.length > 2 ? 'new' : 'old'], next_cursor: fetchPage.mock.calls.length > 2 ? null : 'o2' })));
    const { result, rerender } = renderHook(({ scope }) => usePaged(fetchPage, (p) => p.items, [scope]), { initialProps: { scope: 'a' } });
    await waitFor(() => expect(result.current.items).toEqual(['old']));
    act(() => result.current.loadMore());
    rerender({ scope: 'b' });
    await waitFor(() => expect(result.current.items).toEqual(['new']));
    await act(async () => lateNext.release({ items: ['old-2'], next_cursor: null }));
    expect(result.current.items).toEqual(['new']);
  });
});

describe('axe on a list with more to load and on a failed next page', () => {
  const violations = async () => {
    const r = await axe.run(document.body, {
      runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
      rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
    });
    return r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`);
  };

  it('finds nothing with a Load more button, nor with the error and the button together', async () => {
    mockApi({ 'GET /v1/albums': (c) => (cursorOf(c) === 'p2' ? { status: 500, body: { code: 'internal', title: 'broken', status: 500 } } : { body: albumPages[cursorOf(c)] }) });
    open('/music');
    await userEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    await screen.findByRole('alert');
    expect(await violations()).toEqual([]);
  });
});

type Scoped = { items: string[]; next_cursor: string | null };

describe('lists that change scope or load fast', () => {
  it('a list that changes scope shows nothing of the old scope while the new one loads', async () => {
    let release: (p: Scoped) => void = () => {};
    const fetchPage = vi.fn(() => (fetchPage.mock.calls.length === 1 ? Promise.resolve<Scoped>({ items: ['old'], next_cursor: 'o2' }) : new Promise<Scoped>((r) => (release = r))));
    const { result, rerender } = renderHook(({ scope }) => usePaged(fetchPage, (p) => p.items, [scope]), { initialProps: { scope: 'a' } });
    await waitFor(() => expect(result.current.items).toEqual(['old']));
    rerender({ scope: 'b' });
    expect(result.current.loading).toBe(true);
    expect(result.current.items).toBeUndefined();
    await act(async () => release({ items: ['new'], next_cursor: null }));
  });

  it('two loadMore calls in one tick read the page once', async () => {
    const fetchPage = vi.fn(async (c?: string): Promise<Scoped> => (c === 'b' ? { items: ['3'], next_cursor: null } : { items: ['1'], next_cursor: 'b' }));
    const { result } = renderHook(() => usePaged(fetchPage, (p) => p.items));
    await waitFor(() => expect(result.current.items).toEqual(['1']));
    await act(async () => {
      result.current.loadMore();
      result.current.loadMore();
    });
    expect(fetchPage.mock.calls.filter((c) => c[0] === 'b')).toHaveLength(1);
    expect(result.current.items).toEqual(['1', '3']);
  });

  it('the audit log does not label the old search’s rows with the new search while it loads', async () => {
    configureSession('admin');
    signedIn();
    let release: () => void = () => {};
    const e = (n: number) => ({ id: `${n}`.padStart(32, '0'), actor: `actor${n}`, operation: 'x.y', target: 't', created_at: '2026-12-01T10:00:00Z' });
    mockApi({ 'GET /v1/admin/audit': (c) => (c.query.get('q') ? { body: { entries: [e(9)], next_cursor: '' } } : { body: { entries: [e(1), e(2)], next_cursor: '' } }) });
    const real = globalThis.fetch;
    globalThis.fetch = (async (req: Request) => {
      if (new URL(req.url).searchParams.get('q')) await new Promise<void>((r) => (release = r));
      return real(req);
    }) as typeof fetch;
    window.history.replaceState(null, '', '/admin/audit');
    render(<Console />);
    await screen.findByText('actor1');
    await userEvent.type(screen.getByLabelText('Search actor, operation or target'), 'zed');
    await userEvent.click(screen.getByRole('button', { name: 'Search' }));
    // The loading state is announced (the audit page has its own count status too).
    await waitFor(() => expect(screen.getAllByRole('status').some((e) => e.textContent?.startsWith('Loading'))).toBe(true));
    expect(screen.queryByText('actor1')).toBeNull();
    release();
  });
});
