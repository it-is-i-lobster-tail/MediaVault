// Browsing edge cases: odd ids, failing lists, empty lists, page sizes, quiet console.
import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mockApi } from '../test/mockApi';
import { Site } from './Site';

const open = (path: string) => {
  window.history.replaceState(null, '', path);
  return render(<Site />);
};
const pics = () => [...document.querySelectorAll('img')].map((i) => i.getAttribute('src'));
const odd = 'a b/c?d#e%f&g';
const item = (id: string, title: string, art?: string) => ({
  id,
  library_id: 'lib-1',
  kind: 'movie',
  title,
  sort_title: title,
  can_download: false,
  child_count: 0,
  added_at: 1,
  artwork: art ? { poster: { id: art, etag: 'e', width: 1, height: 1 } } : {},
  user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 },
});
const album = (id: string, hash: string | null) => ({ id, library_id: 'music', title: 'Odd Album', album_artist: { id: 'x y', name: 'Someone' }, year: 2019, track_count: 1, artwork_hash: hash });

afterEach(() => vi.restoreAllMocks());

describe('ids that need encoding', () => {
  it('stay inside one path segment or one query value in artwork URLs and links', async () => {
    mockApi({
      'GET /api/v1/items': { body: { items: [item(odd, 'Odd Film', odd)], next_cursor: null } },
      'GET /v1/albums': { body: { albums: [album(odd, odd)], next_cursor: '' } },
    });
    const { unmount } = open('/video/libraries/lib-1');
    const link = await screen.findByRole('link', { name: 'Odd Film' });
    expect(link.getAttribute('href')).toBe(`/video/items/${encodeURIComponent(odd)}`);
    expect(pics()).toEqual([`/api/v1/artwork/${encodeURIComponent(odd)}/small`]);
    unmount();
    open('/music');
    expect((await screen.findByRole('link', { name: 'Odd Album' })).getAttribute('href')).toBe(`/music/albums/${encodeURIComponent(odd)}`);
    expect(pics()).toEqual([`/v1/artwork/${encodeURIComponent(odd)}?size=96`]);
    // The id cannot add a second parameter.
    expect(new URL(pics()[0]!, 'http://x').searchParams.get('size')).toBe('96');
  });
});

describe('a list that fails or is empty', () => {
  it('a 5xx shows the error with Retry, keeps the session, and Retry recovers', async () => {
    let fail = true;
    mockApi({ 'GET /v1/albums': () => (fail ? { status: 503, body: { code: 'unavailable', title: 'down', status: 503 } } : { body: { albums: [album('1'.repeat(32), null)], next_cursor: '' } }) });
    open('/music');
    await screen.findByRole('button', { name: /retry/i });
    expect(screen.queryByText('Your session ended. Sign in again.')).toBeNull();
    fail = false;
    await userEvent.click(screen.getByRole('button', { name: /retry/i }));
    await screen.findByRole('link', { name: 'Odd Album' });
  });

  it('a failed Load more keeps the rows already shown', async () => {
    mockApi({
      'GET /api/v1/items': (c) => (c.query.get('cursor') ? { status: 500, body: { code: 'internal', title: 'x', status: 500 } } : { body: { items: [item('a', 'First')], next_cursor: 'n' } }),
    });
    open('/video/libraries/lib-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    await screen.findByRole('button', { name: /retry/i });
    expect(screen.getByRole('link', { name: 'First' })).toBeTruthy();
    expect(screen.queryByText('Your session ended. Sign in again.')).toBeNull();
  });

  it('empty lists say so, with no Load more', async () => {
    mockApi({ 'GET /api/v1/items': { body: { items: [], next_cursor: null } }, 'GET /v1/albums': { body: { albums: [], next_cursor: '' } } });
    const { unmount } = open('/video/libraries/lib-1');
    await screen.findByText('This library is empty.');
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    unmount();
    open('/music');
    await screen.findByText('No music yet.');
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
  });
});

describe('Load more', () => {
  it('a double click reads one page, and the page sizes stay within the APIs’ maxima', async () => {
    const m = mockApi({
      'GET /v1/albums': (c) => (c.query.get('cursor') ? { body: { albums: [album('2'.repeat(32), null)], next_cursor: '' } } : { body: { albums: [album('1'.repeat(32), null)], next_cursor: 'n' } }),
      'GET /v1/books': { body: { books: [], next_cursor: '' } },
      'GET /v1/shows': { body: { shows: [], next_cursor: '' } },
      'GET /api/v1/libraries': { body: { items: [], next_cursor: null } },
    });
    open('/music');
    const more = await screen.findByRole('button', { name: 'Load more' });
    await userEvent.dblClick(more);
    await vi.waitFor(() => expect(screen.getAllByRole('link', { name: 'Odd Album' })).toHaveLength(2));
    expect(m.find('GET', '/v1/albums').map((c) => c.query.get('cursor'))).toEqual([null, 'n']);
    for (const p of ['/audiobooks', '/podcasts', '/video']) {
      window.history.pushState(null, '', p);
      window.dispatchEvent(new PopStateEvent('popstate'));
    }
    await vi.waitFor(() => expect(m.find('GET', '/api/v1/libraries').length).toBeGreaterThan(0));
    for (const c of m.calls) {
      const limit = c.query.get('limit');
      if (limit === null) continue;
      expect(Number(limit), `${c.path}`).toBeLessThanOrEqual(c.path.startsWith('/api/v1') ? 200 : 100);
    }
  });
});

describe('console output', () => {
  it('stays empty through lists, a failing picture and a failing read', async () => {
    const spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k).mockImplementation(() => {}));
    mockApi({ 'GET /v1/albums': { body: { albums: [album('1'.repeat(32), 'f'.repeat(64))], next_cursor: '' } }, 'GET /v1/books': { status: 500, body: { code: 'internal', title: 'secret-title', status: 500 } } });
    const { unmount } = open('/music');
    await screen.findByRole('link', { name: 'Odd Album' });
    await act(async () => void document.querySelector('img')!.dispatchEvent(new Event('error')));
    unmount();
    open('/audiobooks');
    await screen.findByRole('button', { name: /retry/i });
    for (const s of spies) expect(s).not.toHaveBeenCalled();
  });
});
