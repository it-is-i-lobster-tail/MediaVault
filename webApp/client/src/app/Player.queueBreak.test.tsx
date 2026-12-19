import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import { getSession, refreshSession, setSession } from '../api/client';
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

// lost: the server applies the PUT, and its answer never arrives.
type Mode = 'ok' | 'expired' | 503 | 429 | 404 | 403 | 'network' | 'lost';
interface Book {
  id: string;
  mode: Mode;
  rev: number;
  stored: object;
  hold: Promise<void> | undefined;
  inFlight: number;
  keepalive: boolean[];
  maxInFlight: number;
}

/**
 * Several books on one server (writers are kept per book for the page's
 * life, so each test takes its own letters). refresh is how a refresh is
 * answered; each book's mode says how its PUTs are.
 */
function world(letters: string[]) {
  const books = new Map<string, Book>();
  const s = { refresh: 503 as number };
  const routes: Record<string, (c: Call) => { status?: number; body?: unknown }> = {
    'GET /core/v1/me': () => (anyExpired() ? { status: 401, body: { code: 'unauthorized' } } : { body: fx.adminUser }),
    'POST /core/v1/auth/refresh': () => {
      if (s.refresh !== 200) return { status: s.refresh, body: { code: 'refresh' } };
      for (const b of books.values()) if (b.mode === 'expired') b.mode = 'ok';
      return { body: {} };
    },
  };
  const anyExpired = () => [...books.values()].some((b) => b.mode === 'expired');
  for (const letter of letters) {
    const id = letter.repeat(32);
    const b: Book = { id, mode: 'ok', rev: 1, stored: { track_id: part(0).id, position_ms: 1000, media_revision: digest, completed: false }, hold: undefined, inFlight: 0, keepalive: [], maxInFlight: 0 };
    books.set(id, b);
    routes[`GET /v1/books/${id}`] = () => ({ body: { id, library_id: 'family', title: `Book ${letter}`, author: 'A', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 1_200_000, track_count: 2, tracks: [part(0), part(1)] } });
    routes[`GET /v1/me/progress/${id}`] = () => ({ body: { ...b.stored, revision: rv(b.rev) } });
    routes[`PUT /v1/me/progress/${id}`] = (c) => {
      if (b.mode === 'network') throw new TypeError('Failed to fetch');
      if (b.mode === 'expired') return { status: 401, body: { code: 'unauthorized' } };
      if (b.mode !== 'ok' && b.mode !== 'lost') return { status: b.mode, body: { code: 'unavailable' } };
      if (c.headers.get('If-Match') !== `"${rv(b.rev)}"`) return { status: 412, body: { code: 'stale_revision' } };
      b.rev++;
      b.stored = c.body as object;
      if (b.mode === 'lost') throw new TypeError('Failed to fetch');
      return { body: { ...(c.body as object), revision: rv(b.rev) } };
    };
  }
  const m = mockApi(routes);
  const real = globalThis.fetch;
  globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
    const req = typeof input === 'string' ? undefined : input;
    const b = req && req.method === 'PUT' ? [...books.values()].find((x) => req.url.endsWith(`/progress/${x.id}`)) : undefined;
    if (!b) return real(input, init);
    b.inFlight++;
    b.keepalive.push(req!.keepalive);
    b.maxInFlight = Math.max(b.maxInFlight, b.inFlight);
    try {
      if (b.hold) await b.hold;
      return await real(input, init);
    } finally {
      b.inFlight--;
    }
  }) as typeof fetch;
  const of = (letter: string) => {
    const b = books.get(letter.repeat(32))!;
    const puts = () => m.find('PUT', `/v1/me/progress/${b.id}`);
    const pos = () => puts().map((p) => (p.body as { position_ms: number }).position_ms);
    return { b, puts, pos };
  };
  return { s, m, of, refreshes: () => m.find('POST', '/core/v1/auth/refresh') };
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

const hold = (b: Book) => {
  let release!: () => void;
  b.hold = new Promise((r) => (release = r));
  return async () => {
    b.hold = undefined;
    release();
    await settle();
  };
};

describe('position write queue under stress', () => {
  let spies: MockInstance[] = [];
  beforeEach(() => {
    spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k).mockImplementation(() => {}));
  });
  afterEach(() => {
    vi.useRealTimers();
    // Nothing is logged, so no position or id reaches the console.
    for (const sp of spies) expect(sp).not.toHaveBeenCalled();
    spies.forEach((sp) => sp.mockRestore());
  });

  it('a write that arrives while a PUT is in flight that then fails: the newest is retried, never the old one', async () => {
    const w = world(['a']);
    const { b, puts, pos } = w.of('a');
    const el = await play(b.id);
    b.mode = 503;
    const release = hold(b);
    await pauseAt(el, 5);
    await pauseAt(el, 6);
    await release();
    expect(pos()).toEqual([5000]);
    await advance(5_000);
    expect(pos()).toEqual([5000, 6000]);
    // Another write while the retry is held in flight, then it fails too.
    const release2 = hold(b);
    await advance(15_000);
    await pauseAt(el, 7);
    await pauseAt(el, 8);
    await release2();
    await advance(60_000);
    b.mode = 'ok';
    await advance(60_000);
    expect(pos().at(-1)).toBe(8000);
    expect(pos()).not.toContain(7000);
    expect(puts().every((p) => p.headers.get('If-Match') === `"${rv(1)}"` || p.headers.get('If-Match') === `"${rv(2)}"`)).toBe(true);
    expect(b.maxInFlight).toBe(1);
    expect(b.rev).toBe(2);
  });

  it('a success after retries: later writes chain on the new revision', async () => {
    const w = world(['b']);
    const { b, puts } = w.of('b');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    await advance(5_000);
    b.mode = 'ok';
    await advance(15_000);
    expect(b.rev).toBe(2);
    await pauseAt(el, 9);
    await pauseAt(el, 10);
    expect(puts().at(-2)!.headers.get('If-Match')).toBe(`"${rv(2)}"`);
    expect(puts().at(-1)!.headers.get('If-Match')).toBe(`"${rv(3)}"`);
    expect(b.rev).toBe(4);
    expect(b.maxInFlight).toBe(1);
  });

  it('a sign-out while a PUT is in flight that then fails: nothing is retried, and signing back in resumes writing', async () => {
    const w = world(['c']);
    const { b, puts } = w.of('c');
    const el = await play(b.id);
    b.mode = 'network';
    const release = hold(b);
    await pauseAt(el, 5);
    await pauseAt(el, 6);
    act(() => setSession({ status: 'signed-out', user: undefined, reason: 'signed-out' }));
    await release();
    await advance(300_000);
    expect(puts()).toHaveLength(1);

    // Signed in again, the same book is played again.
    vi.useRealTimers();
    cleanup();
    b.mode = 'ok';
    setSession({ status: 'unknown', user: undefined, reason: '' });
    const el2 = await play(b.id);
    await pauseAt(el2, 12);
    expect(puts()).toHaveLength(2);
    expect(puts()[1]!.headers.get('If-Match')).toBe(`"${rv(1)}"`);
    expect(b.rev).toBe(2);
    await advance(300_000);
    expect(puts()).toHaveLength(2);
  });

  it('a sign-out during backoff, then a new play on the same page session: writing resumes', async () => {
    const w = world(['d']);
    const { b, puts } = w.of('d');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    act(() => setSession({ status: 'signed-out', user: undefined, reason: 'signed-out' }));
    await advance(300_000);
    expect(puts()).toHaveLength(1);
    vi.useRealTimers();
    cleanup();
    b.mode = 'ok';
    setSession({ status: 'unknown', user: undefined, reason: '' });
    const el2 = await play(b.id);
    await pauseAt(el2, 3);
    expect(puts()).toHaveLength(2);
    expect(b.rev).toBe(2);
  });

  it('a 412 during backoff: the retry that meets it is the last', async () => {
    const w = world(['e']);
    const { b, puts } = w.of('e');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    // Another device saved meanwhile; the server is back.
    b.mode = 'ok';
    b.rev = 7;
    await advance(5_000);
    expect(puts()).toHaveLength(2);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    await advance(300_000);
    await pauseAt(el, 9);
    expect(puts()).toHaveLength(2);
    expect(b.rev).toBe(7);
  });

  it('a 412 met by a new write during backoff: the write goes at once, then no retries', async () => {
    const w = world(['f']);
    const { b, puts } = w.of('f');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    b.mode = 'ok';
    b.rev = 7;
    await pauseAt(el, 6);
    expect(puts()).toHaveLength(2);
    await advance(300_000);
    expect(puts()).toHaveLength(2);
  });

  it('a 404, then a new play (arm): writing resumes', async () => {
    const w = world(['g']);
    const { b, puts } = w.of('g');
    const el = await play(b.id);
    b.mode = 404;
    await pauseAt(el, 5);
    await advance(120_000);
    await pauseAt(el, 7);
    expect(puts()).toHaveLength(1);
    vi.useRealTimers();
    cleanup();
    b.mode = 'ok';
    const el2 = await play(b.id);
    await pauseAt(el2, 9);
    expect(puts()).toHaveLength(2);
    expect(puts()[1]!.headers.get('If-Match')).toBe(`"${rv(1)}"`);
    expect(b.rev).toBe(2);
  });

  it('many failures in a row: one alert, bounded PUTs, no piling timers', async () => {
    const w = world(['h']);
    const { b, puts } = w.of('h');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    const timers = vi.getTimerCount();
    await advance(600_000);
    // 0 s, 5 s, 20 s, then every 60 s: 12 in ten minutes.
    expect(puts().length).toBeGreaterThanOrEqual(11);
    expect(puts().length).toBeLessThanOrEqual(13);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(vi.getTimerCount()).toBeLessThanOrEqual(timers);
    // A burst of new writes, each at once and each failing, leaves one timer.
    for (let i = 0; i < 20; i++) await pauseAt(el, 10 + i);
    expect(vi.getTimerCount()).toBeLessThanOrEqual(timers);
    const n = puts().length;
    await advance(60_000);
    expect(puts().length).toBe(n + 1);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(b.maxInFlight).toBe(1);
    expect(getSession().status).toBe('signed-in');
  });

  it('a refresh that works while no retry waits sends nothing, and nothing second while one is in flight', async () => {
    const w = world(['i']);
    const { b, puts } = w.of('i');
    const el = await play(b.id);
    w.s.refresh = 200;
    await act(async () => void (await refreshSession('ahead')));
    await settle();
    expect(puts()).toHaveLength(0);
    await pauseAt(el, 5);
    expect(puts()).toHaveLength(1);
    await act(async () => void (await refreshSession('ahead')));
    await settle();
    expect(puts()).toHaveLength(1);

    // In flight and failing: a refresh meanwhile starts no second PUT.
    b.mode = 503;
    const release = hold(b);
    await pauseAt(el, 6);
    await act(async () => void (await refreshSession('ahead')));
    await settle();
    await release();
    expect(puts()).toHaveLength(2);
    expect(b.maxInFlight).toBe(1);

    // While a retry waits, a refresh sends it at once, only once.
    await act(async () => void (await refreshSession('ahead')));
    await settle();
    expect(puts()).toHaveLength(3);
    expect(w.refreshes().length).toBeGreaterThan(0);
  });

  it('two books at once keep separate queues, revisions and failures', async () => {
    const w = world(['j', 'k']);
    const j = w.of('j');
    const k = w.of('k');
    const elJ = await play(j.b.id);
    j.b.mode = 503;
    await pauseAt(elJ, 5);
    expect(j.puts()).toHaveLength(1);

    // The clock stays faked: J's retry timer lives on it.
    cleanup();
    open(`/audiobooks/${k.b.id}`);
    await settle();
    fireEvent.click(screen.getAllByRole('button', { name: 'Play' })[0]!);
    await settle();
    const elK = document.querySelector('audio')!;
    await pauseAt(elK, 8);
    await pauseAt(elK, 9);
    expect(k.pos()).toEqual([8000, 9000]);
    expect(k.puts()[1]!.headers.get('If-Match')).toBe(`"${rv(2)}"`);
    expect(k.b.rev).toBe(3);

    // J retries on its own timer, with its own revision and its own wait.
    j.b.mode = 'ok';
    await advance(5_000);
    expect(j.pos().filter((p) => p === 5000).length).toBeGreaterThanOrEqual(2);
    expect(j.puts()[1]!.headers.get('If-Match')).toBe(`"${rv(1)}"`);
    expect(j.b.rev).toBe(2);
    expect(k.puts()).toHaveLength(2);
  });

  it('a pagehide during backoff sends the position at once', async () => {
    const w = world(['l']);
    const { b, puts, pos } = w.of('l');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    b.mode = 'ok';
    el.currentTime = 9;
    act(() => void window.dispatchEvent(new Event('pagehide')));
    await settle();
    expect(pos()).toEqual([5000, 9000]);
    expect(b.keepalive[1]).toBe(true);
    expect(b.rev).toBe(2);
    await advance(300_000);
    expect(puts()).toHaveLength(2);
  });

  it('an unmount during backoff sends the position at once, not after the wait', async () => {
    const w = world(['m']);
    const { b, pos } = w.of('m');
    const el = await play(b.id);
    b.mode = 503;
    await pauseAt(el, 5);
    b.mode = 'ok';
    el.currentTime = 9;
    cleanup();
    await advance(0);
    await settle();
    expect(pos()).toEqual([5000, 9000]);
    expect(b.keepalive[1]).toBe(true);
    expect(b.rev).toBe(2);
  });

  it('a pagehide while a failing PUT is in flight: the closing position is the one retried', async () => {
    const w = world(['n']);
    const { b, pos } = w.of('n');
    const el = await play(b.id);
    b.mode = 503;
    const release = hold(b);
    await pauseAt(el, 5);
    el.currentTime = 9;
    act(() => void window.dispatchEvent(new Event('pagehide')));
    await release();
    b.mode = 'ok';
    await advance(5_000);
    expect(pos()).toEqual([5000, 9000]);
    expect(b.rev).toBe(2);
  });

  it('a PUT the server applied whose answer was lost: the 412 its retry meets is checked against the stored place, and writing goes on', async () => {
    const w = world(['o']);
    const { b, puts, pos } = w.of('o');
    const el = await play(b.id);
    const reads = () => w.m.find('GET', `/v1/me/progress/${b.id}`).length;
    const before = reads();
    b.mode = 'lost';
    await pauseAt(el, 5);
    expect(b.rev).toBe(2);
    b.mode = 'ok';
    await advance(5_000);
    expect(puts()).toHaveLength(2);
    expect(reads()).toBe(before + 1);
    // The stored revision is adopted: the next write chains on it, and nothing is retried.
    await advance(300_000);
    expect(puts()).toHaveLength(2);
    await pauseAt(el, 9);
    expect(pos()).toEqual([5000, 5000, 9000]);
    expect(puts()[2]!.headers.get('If-Match')).toBe(`"${rv(2)}"`);
    expect(b.rev).toBe(3);
    expect(screen.getAllByRole('alert')).toHaveLength(1);
  });

  it('a lost answer, then another device saves: the 412 stands and the writing ends', async () => {
    const w = world(['x']);
    const { b, puts } = w.of('x');
    const el = await play(b.id);
    const reads = () => w.m.find('GET', `/v1/me/progress/${b.id}`).length;
    const before = reads();
    b.mode = 'lost';
    await pauseAt(el, 5);
    b.stored = { track_id: part(1).id, position_ms: 70_000, media_revision: digest, completed: false };
    b.rev++;
    b.mode = 'ok';
    await advance(5_000);
    expect(puts()).toHaveLength(2);
    expect(reads()).toBe(before + 1);
    await advance(300_000);
    await pauseAt(el, 9);
    expect(puts()).toHaveLength(2);
    expect(b.stored).toEqual({ track_id: part(1).id, position_ms: 70_000, media_revision: digest, completed: false });
    expect(screen.getAllByRole('alert')).toHaveLength(1);
  });

  it('a 412 with no lost answer before it reads nothing and ends the writing', async () => {
    const w = world(['y']);
    const { b, puts } = w.of('y');
    const el = await play(b.id);
    const reads = () => w.m.find('GET', `/v1/me/progress/${b.id}`).length;
    const before = reads();
    b.rev = 5;
    await pauseAt(el, 5);
    await advance(300_000);
    expect(puts()).toHaveLength(1);
    expect(reads()).toBe(before);
  });
});
