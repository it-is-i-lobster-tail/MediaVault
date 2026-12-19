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
const book = { id: bookId, library_id: 'family', title: 'Long Walk', author: 'A. Writer', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 1_200_000, track_count: 2, tracks: [part(0), part(1)] };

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

describe('audio progress edge cases', () => {
  it('a failing save (5xx) is retried by the next save and never signs out', async () => {
    let fail = true;
    const m = mockApi({
      [`GET /v1/books/${bookId}`]: { body: book },
      [`PUT /v1/me/progress/${bookId}`]: () => (fail ? { status: 503, body: { code: 'unavailable' } } : { body: { track_id: part(0).id, position_ms: 9000, media_revision: digest, completed: false, revision: 'a'.repeat(32) } }),
    });
    open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    el.currentTime = 5;
    fire(el, 'pause');
    expect(await screen.findByRole('alert')).toBeTruthy();
    fail = false;
    el.currentTime = 9;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(2));
    expect(m.find('POST', '/core/v1/auth/logout')).toHaveLength(0);
    expect(m.find('POST', '/core/v1/auth/refresh')).toHaveLength(0);
  });

  it('a position of 0 is never written over a stored place', async () => {
    const { m } = bookServer({ track_id: part(0).id, position_ms: 30_000 });
    open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    fire(el, 'pause');
    fire(el, 'playing');
    await settle();
    expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(0);
  });

  it('a position past the end of the track is saved as the track length', async () => {
    const { m } = bookServer();
    open(`/audiobooks/${bookId}`);
    await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
    await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
    const el = document.querySelector('audio')!;
    el.currentTime = 700;
    fire(el, 'pause');
    await waitFor(() => expect(m.find('PUT', `/v1/me/progress/${bookId}`)).toHaveLength(1));
    expect((m.find('PUT', `/v1/me/progress/${bookId}`)[0]!.body as { position_ms: number }).position_ms).toBe(600_000);
  });
});
