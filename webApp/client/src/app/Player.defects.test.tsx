import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { describe, expect, it } from 'vitest';
import { mockApi, type Call } from '../test/mockApi';
import { Site } from './Site';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Site />);
}
function fire(el: HTMLMediaElement, type: string) {
  act(() => void el.dispatchEvent(new Event(type)));
}
const settle = () => new Promise((r) => setTimeout(r, 20));

const digest = 'e'.repeat(64);
const bookId = 'b'.repeat(32);
const part = (n: number) => ({ id: String(n).repeat(32), index: n, start_ms: n * 600_000, codec: 'mp3', duration_ms: 600_000, media_revision: digest, available: true, chapters: [] });
const book = {
  id: bookId,
  library_id: 'family',
  title: 'Long Walk',
  author: 'A. Writer',
  narrator: '',
  series: '',
  available: true,
  artwork_hash: null,
  duration_ms: 1_200_000,
  track_count: 2,
  tracks: [part(0), part(1)],
};

/** A server that keeps one position and answers 412 to a stale If-Match, as the spec says. */
function bookServer(initial?: { track_id: string; position_ms: number }) {
  let rev = 1;
  let stored = initial ? { ...initial, media_revision: digest, completed: false } : undefined;
  const m = mockApi({
    [`GET /v1/books/${bookId}`]: { body: book },
    [`GET /v1/me/progress/${bookId}`]: () => (stored ? { body: { ...stored, revision: String(rev).padStart(32, '0') } } : { status: 404, body: { code: 'not_found' } }),
    [`PUT /v1/me/progress/${bookId}`]: (c: Call) => {
      const match = c.headers.get('If-Match');
      const fresh = stored ? match === `"${String(rev).padStart(32, '0')}"` : c.headers.get('If-None-Match') === '*';
      if (!fresh) return { status: 412, body: { code: 'stale_revision' } };
      stored = c.body as typeof stored;
      rev++;
      return { body: { ...stored, revision: String(rev).padStart(32, '0') } };
    },
  });
  return { m, saved: () => stored };
}

describe('audio progress defects', () => {
  // Defect probes: both need the server's own revision rule to show.
  it('finishing a track leaves the place at the start of the next after the player goes away', async () => {
    const { m, saved } = bookServer();
    const page = open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    el.currentTime = 600;
    fire(el, 'ended');
    await waitFor(() => expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(1));
    page.unmount();
    await settle();
    expect(saved()).toMatchObject({ track_id: part(1).id, position_ms: 0 });
  });

  it('switching to another part keeps saving the new part', async () => {
    const { m, saved } = bookServer({ track_id: part(0).id, position_ms: 10_000 });
    open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    document.querySelector('audio')!.currentTime = 20;
    await userEvent.click(screen.getAllByRole('button', { name: 'Play' })[1]!);
    await settle();
    const el = document.querySelector('audio')!;
    el.currentTime = 33;
    fire(el, 'pause');
    await settle();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(saved()).toMatchObject({ track_id: part(1).id, position_ms: 33_000 });
    expect(m.find('PUT', `/v1/me/progress/${bookId}`).length).toBeGreaterThan(1);
  });
});

describe('closing the tab', () => {
  it('stops the video play session on pagehide, and only once', async () => {
    const m = mockApi({
      'GET /api/v1/items/film-1': { body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } } },
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'direct', url: '/api/v1/play/s1/tok/file', audio_tracks: [], subtitle_tracks: [], resume_position_ms: 0 } },
      'DELETE /api/v1/playback/sessions/s1': { status: 204 },
    });
    const page = open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    document.querySelector('video')!.currentTime = 12;
    act(() => void window.dispatchEvent(new Event('pagehide')));
    await waitFor(() => expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1));
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')[0]!.body).toEqual({ position_ms: 12_000 });
    page.unmount();
    await settle();
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1);
  });
});
