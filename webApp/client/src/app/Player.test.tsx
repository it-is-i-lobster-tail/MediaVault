import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act, StrictMode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mockApi, type Call } from '../test/mockApi';
import { Site } from './Site';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Site />);
}

function fire(el: HTMLMediaElement, type: string) {
  act(() => void el.dispatchEvent(new Event(type)));
}

const revision = '7c1e4b9a2d3f5e6071829a0b1c2d3e4f';
const digest = 'e'.repeat(64);

describe('video progress', () => {
  afterEach(() => vi.useRealTimers());

  /** A film whose stored position is what the last progress report said. */
  function film() {
    let position = 90_000;
    const m = mockApi({
      'GET /api/v1/items/film-1': () => ({ body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: position } } }),
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'direct', url: '/api/v1/play/s1/tok/file', audio_tracks: [], subtitle_tracks: [], resume_position_ms: 90_000 } },
      'POST /api/v1/playback/sessions/s1/progress': (c: Call) => {
        position = (c.body as { position_ms: number }).position_ms;
        return { status: 204 };
      },
      'DELETE /api/v1/playback/sessions/s1': { status: 204 },
    });
    return m;
  }

  it('plays from the resume position, reports every 10 s and on pause, and stops the session on unmount', async () => {
    const m = film();
    const page = open('/video/items/film-1');
    expect(await screen.findByText(/Resume at 1:30/)).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Play' }));
    const el = document.querySelector('video')!;
    fire(el, 'loadedmetadata');
    expect(el.currentTime).toBe(90);

    vi.useFakeTimers();
    fire(el, 'playing');
    el.currentTime = 95;
    await act(() => vi.advanceTimersByTimeAsync(10_000));
    vi.useRealTimers();
    await waitFor(() => expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')).toHaveLength(1));
    expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')[0]!.body).toEqual({ position_ms: 95_000, state: 'playing' });

    el.currentTime = 100;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')).toHaveLength(2));
    expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')[1]!.body).toEqual({ position_ms: 100_000, state: 'paused' });

    page.unmount();
    await waitFor(() => expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1));
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')[0]!.body).toEqual({ position_ms: 100_000 });
  });

  it('shows the paused position after a reload', async () => {
    film();
    const page = open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    const el = document.querySelector('video')!;
    fire(el, 'loadedmetadata');
    el.currentTime = 125;
    fire(el, 'pause');
    await new Promise((r) => setTimeout(r, 10));
    page.unmount();
    open('/video/items/film-1');
    expect(await screen.findByText(/Resume at 2:05/)).toBeTruthy();
  });

  it('keeps the session through the double mount of development builds', async () => {
    const m = film();
    window.history.replaceState(null, '', '/video/items/film-1');
    render(
      <StrictMode>
        <Site />
      </StrictMode>,
    );
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    await new Promise((r) => setTimeout(r, 10));
    expect(document.querySelector('video')).not.toBeNull();
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(0);
  });

  it('marks an item watched and unwatched', async () => {
    const m = mockApi({
      'GET /api/v1/items/film-1': { body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } } },
      'PUT /api/v1/items/film-1/played': { body: { played: true, play_count: 1, favourite: false, position_ms: 0 } },
      'DELETE /api/v1/items/film-1/played': { body: { played: false, play_count: 1, favourite: false, position_ms: 0 } },
    });
    open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Mark watched' }));
    expect(await screen.findByText('watched')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Mark unwatched' }));
    await screen.findByRole('button', { name: 'Mark watched' });
    expect(m.find('PUT', '/api/v1/items/film-1/played')).toHaveLength(1);
    expect(m.find('DELETE', '/api/v1/items/film-1/played')).toHaveLength(1);
  });
});

describe('audiobook and episode progress', () => {
  const bookId = 'b'.repeat(32);
  const part = (n: number) => ({ id: String(n).repeat(32), index: n, start_ms: n * 600_000, codec: 'mp3', duration_ms: 600_000, media_revision: digest, available: true, chapters: [] });
  const book = { id: bookId, library_id: 'family', title: 'Long Walk', author: 'A. Writer', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 1_200_000, track_count: 2, tracks: [part(0), part(1)] };

  it('starts a book track at the stored position and saves it on pause', async () => {
    const m = mockApi({
      [`GET /v1/books/${bookId}`]: { body: book },
      [`GET /v1/me/progress/${bookId}`]: { body: { track_id: part(1).id, position_ms: 30_000, media_revision: digest, completed: false, revision } },
      [`PUT /v1/me/progress/${bookId}`]: (c: Call) => ({ body: { ...(c.body as object), revision: 'f'.repeat(32) } }),
    });
    open(`/audiobooks/${bookId}`);
    expect(await screen.findByText('Resume part 2 at 0:30')).toBeTruthy();
    await userEvent.click(screen.getAllByRole('button', { name: 'Play' })[1]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    fire(el, 'loadedmetadata');
    expect(el.currentTime).toBe(30);
    el.currentTime = 42;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(1));
    const put = m.find('PUT', `/v1/me/progress/${bookId}`)[0]!;
    expect(put.headers.get('If-Match')).toBe(`"${revision}"`);
    expect(put.body).toEqual({ track_id: part(1).id, position_ms: 42_000, media_revision: digest, completed: false });

    // The next save goes against the revision this one returned.
    el.currentTime = 50;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(2));
    expect(m.find('PUT', `/v1/me/progress/${bookId}`)[1]!.headers.get('If-Match')).toBe(`"${'f'.repeat(32)}"`);
  });

  it('stops saving once another device saved meanwhile', async () => {
    const m = mockApi({
      [`GET /v1/books/${bookId}`]: { body: book },
      [`PUT /v1/me/progress/${bookId}`]: { status: 412, body: { code: 'stale_revision' } },
    });
    open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    el.currentTime = 5;
    fire(el, 'pause');
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(m.find('PUT', `/v1/me/progress/${bookId}`)[0]!.headers.get('If-None-Match')).toBe('*');
    el.currentTime = 9;
    fire(el, 'pause');
    await new Promise((r) => setTimeout(r, 10));
    expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(1);
  });

  it('starts an episode at the stored position and saves it on pause', async () => {
    const showId = 's'.repeat(32);
    const ep = { id: 'e'.repeat(32), show_id: showId, title: 'Pilot', notes: '', published_at: '2026-12-01T00:00:00Z', edition_id: 'd'.repeat(32), duration_ms: 1_800_000, availability: 'available', read: false, pin: false, completed: false, queued: false, previously_published: false, artwork_hash: null };
    const m = mockApi({
      [`GET /v1/shows/${showId}`]: { body: { id: showId, title: 'Daily', publisher: 'Pub', followed: true } },
      [`GET /v1/shows/${showId}/episodes`]: { body: { episodes: [ep], next_cursor: '' } },
      [`GET /v1/me/episodes/${ep.id}/progress`]: { body: { edition_id: ep.edition_id, position_ms: 60_000, completed: false, revision } },
      [`PUT /v1/me/episodes/${ep.id}/progress`]: (c: Call) => ({ body: { ...(c.body as object), revision } }),
    });
    open(`/podcasts/${showId}`);
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    fire(el, 'loadedmetadata');
    expect(el.currentTime).toBe(60);
    el.currentTime = 75;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('PUT', `/v1/me/episodes/${ep.id}/progress`)).toHaveLength(1));
    const put = m.find('PUT', `/v1/me/episodes/${ep.id}/progress`)[0]!;
    expect(put.headers.get('If-Match')).toBe(`"${revision}"`);
    expect(put.body).toEqual({ edition_id: ep.edition_id, position_ms: 75_000, completed: false, accept_edition_change: false });
  });
});
