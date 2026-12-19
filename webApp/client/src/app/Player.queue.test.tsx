import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getSession, refreshSession } from '../api/client';
import { mockApi, type Call } from '../test/mockApi';
import * as fx from '../test/fixtures';
import { Site } from './Site';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Site />);
}
function fire(el: HTMLMediaElement, type: string) {
  act(() => void el.dispatchEvent(new Event(type)));
}

// Taken before any test fakes timers: the fetch mock's bodies still need real turns of the loop.
const realTimeout = globalThis.setTimeout;
const settle = async () => {
  for (let i = 0; i < 4; i++) await act(() => new Promise<void>((r) => realTimeout(r, 5)));
};
const advance = async (ms: number) => {
  await act(() => vi.advanceTimersByTimeAsync(ms));
  await settle();
};

const digest = 'e'.repeat(64);
const part = (n: number) => ({ id: String(n).repeat(32), index: n, start_ms: n * 600_000, codec: 'mp3', duration_ms: 600_000, media_revision: digest, available: true, chapters: [] });
const rv = (n: number) => String(n).padStart(32, '0');

type Mode = 'ok' | 'expired' | 503 | 429 | 404 | 403 | 'network';

/**
 * One book (writers are kept per book for the page's life, so each test
 * takes its own letter) on a server whose answers the test switches: mode
 * says how a PUT is answered, refresh how a refresh is, and hold keeps the
 * next PUT from being answered until it is released.
 */
function server(letter: string) {
  const bookId = letter.repeat(32);
  const s = { bookId, mode: 'ok' as Mode, refresh: 503 as number, rev: 1, hold: undefined as Promise<void> | undefined };
  const m = mockApi({
    'GET /core/v1/me': () => (s.mode === 'expired' ? { status: 401, body: { code: 'unauthorized' } } : { body: fx.adminUser }),
    'POST /core/v1/auth/refresh': () => {
      if (s.refresh !== 200) return { status: s.refresh, body: { code: 'refresh' } };
      s.mode = 'ok';
      return { body: {} };
    },
    [`GET /v1/books/${bookId}`]: { body: { id: bookId, library_id: 'family', title: 'Long Walk', author: 'A', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 1_200_000, track_count: 2, tracks: [part(0), part(1)] } },
    [`GET /v1/me/progress/${bookId}`]: () => ({ body: { track_id: part(0).id, position_ms: 1000, media_revision: digest, completed: false, revision: rv(s.rev) } }),
    [`PUT /v1/me/progress/${bookId}`]: (c: Call) => {
      if (s.mode === 'network') throw new TypeError('Failed to fetch');
      if (s.mode === 'expired') return { status: 401, body: { code: 'unauthorized' } };
      if (s.mode !== 'ok') return { status: s.mode, body: { code: 'unavailable' } };
      if (c.headers.get('If-Match') !== `"${rv(s.rev)}"`) return { status: 412, body: { code: 'stale_revision' } };
      s.rev++;
      return { body: { ...(c.body as object), revision: rv(s.rev) } };
    },
  });
  const real = globalThis.fetch;
  globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
    if (typeof input !== 'string' && input.method === 'PUT' && s.hold) await s.hold;
    return real(input, init);
  }) as typeof fetch;
  const puts = () => m.find('PUT', `/v1/me/progress/${bookId}`);
  const at = (i: number) => (puts()[i]!.body as { position_ms: number }).position_ms;
  return { s, m, puts, at, refreshes: () => m.find('POST', '/core/v1/auth/refresh') };
}

/** Opens the book and starts its first part, then fakes the clock the retries run on. */
async function play(bookId: string) {
  open(`/audiobooks/${bookId}`);
  await userEvent.click((await screen.findAllByRole('button', { name: 'Play' }))[0]!);
  await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
  await settle();
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  return document.querySelector('audio')!;
}

async function pauseAt(el: HTMLMediaElement, s: number) {
  el.currentTime = s;
  fire(el, 'pause');
  await settle();
}

describe('position writes that fail', () => {
  afterEach(() => vi.useRealTimers());

  it('a 401 whose refresh failed keeps the write, and sends it once a refresh works', async () => {
    const { s, puts, at } = server('k');
    const el = await play(s.bookId);
    s.mode = 'expired';
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    expect(screen.getByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');

    // Another refresh (a playing element's, say) works before the backoff is out.
    s.refresh = 200;
    await act(async () => void (await refreshSession()));
    await settle();
    expect(puts()).toHaveLength(2);
    expect(at(1)).toBe(5000);
    expect(puts()[1]!.headers.get('If-Match')).toBe(`"${rv(1)}"`);
    expect(s.rev).toBe(2);

    // Saved: nothing is left to retry, and the next write chains on its revision.
    await advance(120_000);
    expect(puts()).toHaveLength(2);
    await pauseAt(el, 8);
    expect(puts()[2]!.headers.get('If-Match')).toBe(`"${rv(2)}"`);
    expect(s.rev).toBe(3);
  });

  it('a 5xx is retried with backoff, and only the newest position is sent', async () => {
    const { s, puts, at } = server('m');
    const el = await play(s.bookId);
    s.mode = 503;
    let release!: () => void;
    s.hold = new Promise((r) => (release = r));
    await pauseAt(el, 5);
    await pauseAt(el, 6);
    await pauseAt(el, 7);
    expect(puts()).toHaveLength(0);
    s.hold = undefined;
    release();
    await settle();
    // One write at a time: the first, and nothing else until it is answered.
    expect(puts()).toHaveLength(1);
    expect(at(0)).toBe(5000);

    // Answered 503, the newest of the queued positions goes after the wait; the 6 s one never does.
    await advance(4_000);
    expect(puts()).toHaveLength(1);
    await advance(1_000);
    expect(puts()).toHaveLength(2);
    expect(at(1)).toBe(7000);

    // The waits grow, then the write is saved against the revision read at the start.
    await advance(14_000);
    expect(puts()).toHaveLength(2);
    s.mode = 'ok';
    await advance(1_000);
    expect(puts()).toHaveLength(3);
    expect(at(2)).toBe(7000);
    expect(puts()[2]!.headers.get('If-Match')).toBe(`"${rv(1)}"`);
    expect(s.rev).toBe(2);
    await advance(120_000);
    expect(puts()).toHaveLength(3);
    expect(puts().map((p) => (p.body as { position_ms: number }).position_ms)).not.toContain(6000);
  });

  it('a network failure is retried until it is saved', async () => {
    const { s, puts, at } = server('n');
    const el = await play(s.bookId);
    s.mode = 'network';
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    await advance(5_000);
    expect(puts()).toHaveLength(2);
    s.mode = 'ok';
    await advance(15_000);
    expect(puts()).toHaveLength(3);
    expect(at(2)).toBe(5000);
    expect(s.rev).toBe(2);
  });

  it('a 412 stops the writing, and nothing is retried', async () => {
    const { s, puts } = server('p');
    const el = await play(s.bookId);
    s.rev = 7; // another device saved since this play read the place
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    expect(screen.getByRole('alert')).toBeTruthy();
    await advance(120_000);
    await pauseAt(el, 9);
    expect(puts()).toHaveLength(1);
    expect(s.rev).toBe(7);
  });

  it.each([
    [404, 'v'],
    [403, 'w'],
  ] as const)('a %s is reported once and never retried', async (mode, letter) => {
    const { s, puts, refreshes } = server(letter);
    const el = await play(s.bookId);
    s.mode = mode;
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    await advance(300_000);
    await pauseAt(el, 9);
    expect(puts()).toHaveLength(1);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(refreshes()).toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
  });

  it('when the session ends, the queued write is dropped', async () => {
    const { s, puts, refreshes } = server('q');
    const el = await play(s.bookId);
    s.mode = 'expired';
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    expect(getSession().status).toBe('signed-in');

    // The retry's refresh is refused: the session is over.
    s.refresh = 401;
    await advance(5_000);
    expect(refreshes()).toHaveLength(2);
    expect(getSession().status).toBe('signed-out');
    const n = puts().length;
    await advance(300_000);
    expect(puts()).toHaveLength(n);
  });

  it.each([
    [503, 's'],
    [429, 't'],
    ['network', 'u'],
  ] as const)('a %s never signs the page out', async (mode, letter) => {
    const { s, puts, refreshes } = server(letter);
    const el = await play(s.bookId);
    s.mode = mode;
    await pauseAt(el, 5);
    await advance(5_000 + 15_000 + 60_000 + 60_000);
    expect(puts()).toHaveLength(5);
    expect(refreshes()).toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
    expect(screen.queryAllByRole('button', { name: 'Play' }).length).toBeGreaterThan(0);
  });
});
