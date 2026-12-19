// The search page: one box, every offered product, grouped results.
import axe from 'axe-core';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fx from '../test/fixtures';
import { mockApi } from '../test/mockApi';
import { searchDelay } from './Search';
import { Site } from './Site';

const hash = (c: string) => c.repeat(64);
const film = { id: 'f0000000-0000-4000-8000-000000000001', library_id: 'lib-1', kind: 'movie', title: 'Lantern Night', sort_title: 'Lantern Night', can_download: false, child_count: 0, added_at: 1, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } };
const album = { kind: 'album', album: { id: 'a'.repeat(32), library_id: 'music', title: 'Lanterns Live', album_artist: { id: 'r'.repeat(32), name: 'The Lanterns' }, artwork_hash: hash('a') } };
const artist = { kind: 'artist', artist: { id: 'r'.repeat(32), name: 'The Lanterns', artwork_hash: null } };
const book = { kind: 'book', book: { id: 'k'.repeat(32), title: 'Lantern Road', artwork_hash: null } };
const show = { kind: 'show', show: { id: 's'.repeat(32), title: 'Lantern Hour', artwork_hash: hash('c') } };

const audio = (c: { query: URLSearchParams }) => {
  const results = { music: [artist, album], audiobooks: [book], podcasts: [show] }[c.query.get('scope') as 'music'] ?? [];
  return { body: { results, next_cursor: '' } };
};

async function open() {
  window.history.replaceState(null, '', '/search');
  render(<Site />);
  return await screen.findByRole('searchbox', { name: 'Search your media' });
}

/** Types into the box and lets the debounce pass. */
async function type(box: HTMLElement, text: string) {
  fireEvent.change(box, { target: { value: text } });
  await act(() => vi.advanceTimersByTimeAsync(searchDelay));
}

afterEach(() => vi.useRealTimers());

describe('search', () => {
  it('asks each offered search once after typing pauses, groups by kind, and opens an item', async () => {
    const m = mockApi({ 'GET /api/v1/search': { body: { items: [film], people: [] } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    fireEvent.change(box, { target: { value: 'l' } });
    fireEvent.change(box, { target: { value: 'lan' } });
    await type(box, 'lantern');
    await screen.findByRole('heading', { name: 'Movies' });

    expect(m.find('GET', '/api/v1/search').map((c) => c.query.get('q'))).toEqual(['lantern']);
    const audioCalls = m.find('GET', '/v1/search');
    expect(audioCalls.map((c) => c.query.get('scope')).sort()).toEqual(['audiobooks', 'music', 'podcasts']);
    expect(audioCalls.every((c) => c.query.get('q') === 'lantern')).toBe(true);
    expect(audioCalls.find((c) => c.query.get('scope') === 'music')!.query.get('kinds')).toBe('artist,album,music_track');

    const groups = screen.getAllByRole('heading', { level: 2 }).map((h) => h.textContent);
    expect(groups).toEqual(['Movies', 'Artists', 'Albums', 'Audiobooks', 'Podcasts']);
    const albums = screen.getByRole('region', { name: 'Albums' });
    expect(within(albums).getByRole('link', { name: 'Lanterns Live' }).getAttribute('href')).toBe(`/music/albums/${'a'.repeat(32)}`);
    expect(albums.querySelector('img')?.getAttribute('src')).toBe(`/v1/artwork/${hash('a')}?size=96`);
    const found = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(found.violations.map((v) => v.id)).toEqual([]);
    // The query never reaches the address bar.
    expect(window.location.href).not.toContain('lantern');

    fireEvent.click(screen.getByRole('link', { name: 'Lantern Night' }));
    expect(window.location.pathname).toBe(`/video/items/${film.id}`);
  });

  it('does not ask a search the server does not offer', async () => {
    const info = { ...fx.serverInfo, services: ['video', 'music', 'web'], search: { video: { at: 'core' }, music: { at: 'off' } } };
    const m = mockApi({ 'GET /core/v1/server': { body: info }, 'GET /api/v1/search': { body: { items: [film], people: [] } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'lantern');
    await screen.findByRole('heading', { name: 'Movies' });
    expect(m.find('GET', '/v1/search')).toHaveLength(0);
  });

  it('keeps the newer answer when an older one arrives late', async () => {
    let releaseOld: () => void = () => {};
    const old = new Promise<void>((r) => (releaseOld = r));
    const m = mockApi({ 'GET /core/v1/server': { body: { ...fx.serverInfo, services: ['video'] } } });
    const fetch = m.fn.getMockImplementation()!;
    m.fn.mockImplementation(async (input, init) => {
      const url = new URL((input as Request).url);
      if (url.pathname === '/api/v1/search') {
        const q = url.searchParams.get('q');
        if (q === 'old') await old;
        const items = [{ ...film, id: q === 'old' ? film.id.replace('1', '2') : film.id, title: q === 'old' ? 'Stale' : 'Fresh' }];
        return new Response(JSON.stringify({ items, people: [] }), { headers: { 'Content-Type': 'application/json' } });
      }
      return fetch(input, init);
    });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'old');
    await type(box, 'new');
    await screen.findByRole('link', { name: 'Fresh' });
    releaseOld();
    await act(() => vi.advanceTimersByTimeAsync(50));
    expect(screen.queryByRole('link', { name: 'Stale' })).toBeNull();
    expect(screen.getByRole('link', { name: 'Fresh' })).toBeTruthy();
  });

  it('says when nothing matches', async () => {
    mockApi({ 'GET /api/v1/search': { body: { items: [], people: [] } }, 'GET /v1/search': { body: { results: [], next_cursor: '' } } });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'zzz');
    expect((await screen.findByRole('status')).textContent).toBe('Nothing matches.');
  });

  it('says when a search fails, without the query, and keeps what did answer', async () => {
    mockApi({ 'GET /api/v1/search': { status: 503, body: { code: 'preparing', request_id: 'rq1' } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'secret words');
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('preparing');
    expect(alert.textContent).not.toContain('secret');
    expect(screen.getByRole('link', { name: 'Lantern Hour' })).toBeTruthy();
  });

  it('says when every search fails', async () => {
    mockApi({ 'GET /core/v1/server': { body: { ...fx.serverInfo, services: ['video'] } }, 'GET /api/v1/search': { status: 500, body: { code: 'internal' } } });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'lantern');
    expect((await screen.findByRole('alert')).textContent).toContain('The request failed.');
  });
});

describe('search edge cases', () => {
  it('sends nothing for blank text and clears results when the box is emptied', async () => {
    const m = mockApi({ 'GET /api/v1/search': { body: { items: [film], people: [] } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, '   ');
    expect(m.find('GET', '/api/v1/search')).toHaveLength(0);
    expect(m.find('GET', '/v1/search')).toHaveLength(0);
    await type(box, 'lantern');
    await screen.findByRole('heading', { name: 'Movies' });
    const sent = m.calls.length;
    await type(box, '');
    expect(screen.queryByRole('heading', { name: 'Movies' })).toBeNull();
    expect(screen.queryByRole('status')).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(searchDelay * 3));
    expect(m.calls.length).toBe(sent);
  });

  it('sends the trimmed text encoded, and keeps it out of the address, the console and the history', async () => {
    const log = ['log', 'info', 'warn', 'error', 'debug'].map((k) => vi.spyOn(console, k as 'log').mockImplementation(() => {}));
    const pushed = vi.spyOn(window.history, 'pushState');
    const m = mockApi({ 'GET /core/v1/server': { body: { ...fx.serverInfo, services: ['video'] } }, 'GET /api/v1/search': { body: { items: [film], people: [] } } });
    const box = await open();
    const before = pushed.mock.calls.length;
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const weird = 'a&b=c#d?e/f é"<>';
    await type(box, `  ${weird}  `);
    await screen.findByRole('heading', { name: 'Movies' });
    const calls = m.find('GET', '/api/v1/search');
    expect(calls).toHaveLength(1);
    expect(calls[0]!.query.get('q')).toBe(weird);
    expect(window.location.href).not.toContain('b=c');
    expect(window.location.href).not.toContain('%C3%A9');
    expect(pushed.mock.calls.length).toBe(before);
    for (const s of log) expect(s).not.toHaveBeenCalled();
    vi.restoreAllMocks();
  });

  it('a 5xx from one service does not sign the person out', async () => {
    const { getSession } = await import('../api/client');
    mockApi({ 'GET /api/v1/search': { status: 500, body: { code: 'internal' } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'lantern');
    await screen.findByRole('alert');
    expect(getSession().status).toBe('signed-in');
    expect(screen.getByRole('link', { name: 'Lantern Road' })).toBeTruthy();
  });

  it('does not ask video when its search is off', async () => {
    const info = { ...fx.serverInfo, services: ['video', 'music'], search: { video: { at: 'off' }, music: { at: 'core' } } };
    const m = mockApi({ 'GET /core/v1/server': { body: info }, 'GET /api/v1/search': { body: { items: [film], people: [] } }, 'GET /v1/search': audio });
    const box = await open();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    await type(box, 'lantern');
    await screen.findByRole('heading', { name: 'Artists' });
    expect(m.find('GET', '/api/v1/search')).toHaveLength(0);
    expect(m.find('GET', '/v1/search').map((c) => c.query.get('scope'))).toEqual(['music']);
  });
});
