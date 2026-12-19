// Browsing every kind: libraries, paged lists, item pages and their artwork.
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { describe, expect, it } from 'vitest';
import { mockApi } from '../test/mockApi';
import { Site } from './Site';

const open = (path: string) => {
  window.history.replaceState(null, '', path);
  return render(<Site />);
};
const cursorOf = (c: { query: URLSearchParams }) => c.query.get('cursor') ?? '';
const hash = (c: string) => c.repeat(64);
const pics = () => [...document.querySelectorAll('img')].map((i) => i.getAttribute('src'));
const placeholders = () => document.querySelectorAll('.art-none').length;

const poster = { id: 'p0000000-0000-4000-8000-000000000001', etag: 'e1', width: 600, height: 900 };
const item = (id: string, kind: string, title: string, extra: Record<string, unknown> = {}) => ({
  id,
  library_id: 'lib-1',
  kind,
  title,
  sort_title: title,
  can_download: false,
  child_count: 0,
  added_at: 1,
  artwork: {},
  user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 },
  ...extra,
});
const detail = (i: ReturnType<typeof item>) => ({ ...i, genres: [], studios: [], people: [], external_ids: {}, versions: [], extras: [] });
const page = (items: unknown[], next_cursor: string | null = null) => ({ body: { items, next_cursor } });

const artist = { id: 'r'.repeat(32), name: 'The Lanterns' };
const album = (n: number, art: boolean) => ({ id: `${n}`.padStart(32, '0'), library_id: 'music', title: `Album ${n}`, album_artist: artist, year: 2019, track_count: 1, artwork_hash: art ? hash(`${n}`) : null });
const book = (art: boolean) => ({ id: 'k'.repeat(32), library_id: 'books', title: 'Long Road', author: 'A. Writer', narrator: 'N. Reader', series: '', available: true, artwork_hash: art ? hash('b') : null, duration_ms: 3_600_000, track_count: 1 });
const show = (art: boolean) => ({ id: 's'.repeat(32), library_id: 'pods', title: 'Night Shift', publisher: 'Radio', followed: false, refreshed_unix: 1, artwork_hash: art ? hash('c') : null });

describe('a video library longer than a page', () => {
  it('shows every item with Load more, a page of 200 at a time, in the server’s order', async () => {
    const films = Array.from({ length: 5 }, (_, n) => item(`f${n}`, 'movie', `Film ${n}`));
    const pages: Record<string, ReturnType<typeof page>> = { '': page(films.slice(0, 2), 'p2'), p2: page(films.slice(2, 4), 'p3'), p3: page(films.slice(4)) };
    const m = mockApi({ 'GET /api/v1/items': (c) => pages[cursorOf(c)]! });
    open('/video/libraries/lib-1');
    await screen.findByRole('link', { name: 'Film 1' });
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByRole('link', { name: 'Film 3' });
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByRole('link', { name: 'Film 4' });
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(screen.getAllByRole('link', { name: /^Film \d$/ })).toHaveLength(5);
    const calls = m.find('GET', '/api/v1/items');
    expect(calls.map(cursorOf)).toEqual(['', 'p2', 'p3']);
    expect(calls.every((c) => c.query.get('limit') === '200' && c.query.get('library_id') === 'lib-1' && !c.query.has('sort'))).toBe(true);
  });
});

describe('artwork in lists', () => {
  it('albums: a small picture for one with artwork, a placeholder for one without', async () => {
    const m = mockApi({ 'GET /v1/albums': { body: { albums: [album(1, true), album(2, false)], next_cursor: '' } } });
    open('/music');
    await screen.findByRole('link', { name: 'Album 2' });
    expect(pics()).toEqual([`/v1/artwork/${hash('1')}?size=96`]);
    expect(placeholders()).toBe(1);
    expect(m.find('GET', '/v1/albums')[0]!.query.has('sort')).toBe(false);
  });

  it('books and shows', async () => {
    mockApi({ 'GET /v1/books': { body: { books: [book(true)], next_cursor: '' } }, 'GET /v1/shows': { body: { shows: [show(false)], next_cursor: '' } } });
    const { unmount } = open('/audiobooks');
    await screen.findByRole('link', { name: 'Long Road' });
    expect(pics()).toEqual([`/v1/artwork/${hash('b')}?size=96`]);
    unmount();
    open('/podcasts');
    await screen.findByRole('link', { name: 'Night Shift' });
    expect(pics()).toEqual([]);
    expect(placeholders()).toBe(1);
  });

  it('video items: the poster when there is one', async () => {
    mockApi({ 'GET /api/v1/items': page([item('f1', 'movie', 'With', { artwork: { poster } }), item('f2', 'movie', 'Without')]) });
    open('/video/libraries/lib-1');
    await screen.findByRole('link', { name: 'Without' });
    expect(pics()).toEqual([`/api/v1/artwork/${poster.id}/small`]);
    expect(placeholders()).toBe(1);
  });

  it('a picture that fails to load becomes the placeholder', async () => {
    mockApi({ 'GET /v1/albums': { body: { albums: [album(1, true)], next_cursor: '' } } });
    open('/music');
    await screen.findByRole('link', { name: 'Album 1' });
    document.querySelector('img')!.dispatchEvent(new Event('error'));
    await screen.findByRole('link', { name: 'Album 1' });
    expect(pics()).toEqual([]);
    expect(placeholders()).toBe(1);
  });
});

describe('the libraries of an account with more than one', () => {
  it('narrow the albums to one library', async () => {
    const m = mockApi({ 'GET /v1/libraries': { body: { libraries: [{ id: 'family' }, { id: 'jazz' }] } }, 'GET /v1/albums': { body: { albums: [album(1, false)], next_cursor: '' } } });
    open('/music');
    await userEvent.click(await screen.findByRole('link', { name: 'jazz' }));
    await screen.findByRole('link', { name: 'All libraries' });
    expect(m.find('GET', '/v1/albums').map((c) => c.query.get('library'))).toEqual([null, 'jazz']);
  });
});

describe('every kind opens its item page', () => {
  const series = item('se1', 'series', 'Harbour Lights', { child_count: 1, artwork: { poster } });
  const season = item('sn1', 'season', 'Season 1', { parent_id: 'se1', can_download: false, child_count: 1 });
  const episode = item('ep1', 'episode', 'Pilot', { parent_id: 'sn1', season_number: 1, index_number: 1, artwork: { thumb: poster } });
  const film = item('fm1', 'movie', 'Night Train', { artwork: { poster } });
  const channel = item('ch1', 'channel', 'Workshop', { child_count: 1 });
  const clip = item('vd1', 'video', 'Lathe basics', { parent_id: 'ch1' });
  const videoRoutes = {
    'GET /api/v1/items': page([film, series, channel]),
    'GET /api/v1/items/:id': (c: { path: string }) => ({ body: detail([series, season, episode, film, channel, clip].find((i) => c.path.endsWith(`/${i.id}`))!) }),
    'GET /api/v1/items/se1/children': page([season]),
    'GET /api/v1/items/se1/episodes': page([episode]),
    'GET /api/v1/items/sn1/children': page([episode]),
    'GET /api/v1/items/ch1/children': page([clip]),
  };
  const heading = (name: string) => screen.findByRole('heading', { level: 1, name });

  it('film: its poster and a Play button', async () => {
    mockApi(videoRoutes);
    open('/video/libraries/lib-1');
    await userEvent.click(await screen.findByRole('link', { name: 'Night Train' }));
    await heading('Night Train');
    expect(screen.getByRole('img', { name: 'Picture of Night Train' }).getAttribute('src')).toBe(`/api/v1/artwork/${poster.id}/medium`);
    expect(screen.getByRole('button', { name: 'Play' })).toBeTruthy();
  });

  it('series: its seasons and every episode', async () => {
    const m = mockApi(videoRoutes);
    open('/video/libraries/lib-1');
    await userEvent.click(await screen.findByRole('link', { name: 'Harbour Lights' }));
    await heading('Harbour Lights');
    expect(await screen.findByRole('link', { name: 'Season 1' })).toBeTruthy();
    expect(within(await screen.findByRole('table', { name: 'All episodes' })).getByRole('link', { name: 'S1 1. Pilot' })).toBeTruthy();
    expect(m.find('GET', '/api/v1/items/se1/episodes')[0]!.query.get('limit')).toBe('200');
  });

  it('season: its episodes, which open the episode', async () => {
    mockApi(videoRoutes);
    open('/video/items/sn1');
    await heading('Season 1');
    expect(placeholders()).toBe(1);
    await userEvent.click(await screen.findByRole('link', { name: 'S1 1. Pilot' }));
    await heading('Pilot');
    expect(screen.getByRole('img', { name: 'Picture of Pilot' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Play' })).toBeTruthy();
  });

  it('channel: its videos, which open the video', async () => {
    mockApi(videoRoutes);
    open('/video/libraries/lib-1');
    await userEvent.click(await screen.findByRole('link', { name: 'Workshop' }));
    await heading('Workshop');
    await userEvent.click(await screen.findByRole('link', { name: 'Lathe basics' }));
    await heading('Lathe basics');
    expect(screen.getByRole('button', { name: 'Play' })).toBeTruthy();
  });

  const a1 = album(1, true);
  const musicRoutes = {
    'GET /v1/albums': { body: { albums: [a1], next_cursor: '' } },
    [`GET /v1/albums/${a1.id}`]: { body: { album: a1, tracks: [] } },
    [`GET /v1/artists/${artist.id}`]: { body: { artist: { ...artist, sort_name: artist.name, musicbrainz_artist_id: null, artwork_hash: null, album_count: 1, track_count: 1, favourite: false }, albums: [a1], appears_on: [] } },
  };

  it('album: its cover, and the artist from there', async () => {
    mockApi(musicRoutes);
    open('/music');
    await userEvent.click(await screen.findByRole('link', { name: 'Album 1' }));
    await heading('Album 1');
    expect(screen.getByRole('img', { name: 'Cover of Album 1' }).getAttribute('src')).toBe(`/v1/artwork/${hash('1')}?size=600`);
    await userEvent.click(screen.getByRole('link', { name: 'The Lanterns' }));
    await heading('The Lanterns');
  });

  it('artist: a placeholder without a picture, and their albums', async () => {
    mockApi(musicRoutes);
    open(`/music/artists/${artist.id}`);
    await heading('The Lanterns');
    expect(placeholders()).toBe(1);
    expect(within(screen.getByRole('table', { name: 'Albums' })).getByRole('link', { name: 'Album 1' })).toBeTruthy();
    expect(pics()).toEqual([`/v1/artwork/${hash('1')}?size=96`]);
  });

  it('book: its cover', async () => {
    const b = book(true);
    mockApi({ 'GET /v1/books': { body: { books: [b], next_cursor: '' } }, [`GET /v1/books/${b.id}`]: { body: { ...b, tracks: [] } } });
    open('/audiobooks');
    await userEvent.click(await screen.findByRole('link', { name: 'Long Road' }));
    await heading('Long Road');
    expect(screen.getByRole('img', { name: 'Cover of Long Road' }).getAttribute('src')).toBe(`/v1/artwork/${hash('b')}?size=600`);
  });

  it('show: its cover and a picture per episode that has one', async () => {
    const s = show(true);
    const ep = (n: number, art: boolean) => ({ id: `${n}`.repeat(32), show_id: s.id, title: `Episode ${n}`, notes: '', published_at: '2026-12-01T10:00:00Z', duration_ms: 60_000, availability: 'available', read: false, pin: false, completed: false, queued: false, previously_published: false, artwork_hash: art ? hash('e') : null });
    mockApi({ 'GET /v1/shows': { body: { shows: [s], next_cursor: '' } }, [`GET /v1/shows/${s.id}`]: { body: s }, [`GET /v1/shows/${s.id}/episodes`]: { body: { episodes: [ep(1, true), ep(2, false)], next_cursor: '' } } });
    open('/podcasts');
    await userEvent.click(await screen.findByRole('link', { name: 'Night Shift' }));
    await heading('Night Shift');
    await screen.findByText('Episode 2');
    expect(pics()).toEqual([`/v1/artwork/${hash('c')}?size=600`, `/v1/artwork/${hash('e')}?size=96`]);
    expect(placeholders()).toBe(1);
  });

  it('axe finds nothing on a series page or an album page with artwork', async () => {
    const run = async () => {
      const r = await axe.run(document.body, {
        runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
        rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
      });
      return r.violations.map((v) => v.id);
    };
    mockApi({ ...videoRoutes, ...musicRoutes });
    const { unmount } = open('/video/items/se1');
    await screen.findByRole('table', { name: 'All episodes' });
    await screen.findByRole('link', { name: 'S1 1. Pilot' });
    expect(await run()).toEqual([]);
    unmount();
    open(`/music/albums/${a1.id}`);
    await heading('Album 1');
    expect(await run()).toEqual([]);
  });
});
