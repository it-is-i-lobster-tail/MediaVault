import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// The client remembers when the access token expires, in the module: each
// test starts from a fresh copy, as a page just loaded.
let mockApi: typeof import('../test/mockApi').mockApi;
let signedIn: typeof import('../test/mockApi').signedIn;
let getSession: typeof import('./client').getSession;
let keepSessionFresh: typeof import('./client').keepSessionFresh;

const minute = 60_000;
/** Tokens as the server answers a browser: blanked, with their expiry. */
const tokens = (lifetime: number) => () => ({ body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + lifetime, refresh_expires_at: Date.now() + 30 * 24 * 60 * minute, server_time: Date.now() } });
const refreshes = (m: { find: (method: string, path: string) => unknown[] }) => m.find('POST', '/core/v1/auth/refresh').length;
const stops: Array<() => void> = [];
const keep = () => {
  const stop = keepSessionFresh();
  stops.push(stop);
  return stop;
};

describe('keepSessionFresh', () => {
  beforeEach(async () => {
    vi.resetModules();
    ({ mockApi, signedIn } = await import('../test/mockApi'));
    ({ getSession, keepSessionFresh } = await import('./client'));
    signedIn();
    vi.useFakeTimers();
  });
  afterEach(async () => {
    stops.splice(0).forEach((s) => s());
    await vi.advanceTimersByTimeAsync(0);
    vi.useRealTimers();
  });

  it('never has two refreshes in flight, however many players ask, and a stopped one stops its timer', async () => {
    const m = mockApi({ 'POST /core/v1/auth/refresh': tokens(15 * minute) });
    // A server that takes 50 ms: a second refresh made meanwhile would be
    // sent with the cookie the first one is rotating out.
    const fast = globalThis.fetch;
    let inFlight = 0;
    let most = 0;
    globalThis.fetch = (async (req: Request) => {
      inFlight++;
      most = Math.max(most, inFlight);
      await new Promise((r) => setTimeout(r, 50));
      inFlight--;
      return fast(req);
    }) as typeof fetch;
    const stopA = keep();
    keep();
    await vi.advanceTimersByTimeAsync(1000);
    expect(refreshes(m)).toBe(1);
    await vi.advanceTimersByTimeAsync(14 * minute);
    expect(refreshes(m)).toBe(2);
    stopA();
    await vi.advanceTimersByTimeAsync(14 * minute);
    // The one left keeps the session fresh; the stopped one adds nothing.
    expect(refreshes(m)).toBe(3);
    expect(most).toBe(1);
  });

  it('follows a lifetime the server changes', async () => {
    let lifetime = 15 * minute;
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => tokens(lifetime)() });
    keep();
    await vi.advanceTimersByTimeAsync(0);
    expect(refreshes(m)).toBe(1);
    lifetime = 5 * minute;
    await vi.advanceTimersByTimeAsync(14 * minute);
    expect(refreshes(m)).toBe(2);
    // Now four minutes to the next one, not fourteen.
    await vi.advanceTimersByTimeAsync(4 * minute + 1000);
    expect(refreshes(m)).toBe(3);
  });

  it('measures the lifetime by the server clock, not the browser clock', async () => {
    const skew = 3 * 60 * minute;
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => ({ body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + skew + 15 * minute, server_time: Date.now() + skew } }) });
    keep();
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(13 * minute);
    expect(refreshes(m)).toBe(1);
    await vi.advanceTimersByTimeAsync(2 * minute);
    expect(refreshes(m)).toBe(2);
  });

  it('puts the page out and stops for good when a refresh is refused', async () => {
    let answer: 'ok' | 'no' = 'ok';
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => (answer === 'ok' ? tokens(15 * minute)() : { status: 401, body: { code: 'unauthenticated' } }) });
    keep();
    await vi.advanceTimersByTimeAsync(0);
    answer = 'no';
    await vi.advanceTimersByTimeAsync(14 * minute);
    expect(refreshes(m)).toBe(2);
    expect(getSession()).toMatchObject({ status: 'signed-out', reason: 'expired' });
    await vi.advanceTimersByTimeAsync(120 * minute);
    expect(refreshes(m)).toBe(2);
  });

  it('puts no token in a URL, in storage or in the console', async () => {
    const log = vi.spyOn(console, 'log').mockImplementation(() => {});
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const err = vi.spyOn(console, 'error').mockImplementation(() => {});
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => ({ body: { access_token: 'SECRET-A', refresh_token: 'SECRET-R', access_expires_at: Date.now() + 15 * minute, server_time: Date.now() } }) });
    keep();
    await vi.advanceTimersByTimeAsync(15 * minute);
    for (const c of m.calls) expect(c.path + c.query.toString()).not.toMatch(/SECRET/);
    expect(window.localStorage.length).toBe(0);
    expect(window.sessionStorage.length).toBe(0);
    for (const s of [log, warn, err]) expect(JSON.stringify(s.mock.calls)).not.toMatch(/SECRET/);
    vi.restoreAllMocks();
  });

  it('a server lifetime under a minute does not make it refresh in a loop', async () => {
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => ({ body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + 30_000, server_time: Date.now() } }) });
    keep();
    await vi.advanceTimersByTimeAsync(5000);
    expect(refreshes(m)).toBe(1);
    // Thirty seconds apart at the least.
    await vi.advanceTimersByTimeAsync(25_000);
    expect(refreshes(m)).toBe(2);
  });

  it('a refresh answer without expiry fields leaves no timer', async () => {
    const m = mockApi({ 'POST /core/v1/auth/refresh': { body: {} } });
    keep();
    await vi.advanceTimersByTimeAsync(60 * minute);
    expect(refreshes(m)).toBe(1);
  });

  it('keeps the session through a refresh the server could not answer, and retries 5 s, 15 s, then every 60 s', async () => {
    let answers = 0;
    const m = mockApi({ 'POST /core/v1/auth/refresh': () => (++answers <= 4 ? { status: 503, body: {} } : tokens(15 * minute)()) });
    keep();
    await vi.advanceTimersByTimeAsync(0);
    expect(refreshes(m)).toBe(1);
    expect(getSession().status).toBe('signed-in');
    await vi.advanceTimersByTimeAsync(5000);
    expect(refreshes(m)).toBe(2);
    await vi.advanceTimersByTimeAsync(15_000);
    expect(refreshes(m)).toBe(3);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(refreshes(m)).toBe(4);
    await vi.advanceTimersByTimeAsync(60_000);
    // The fifth answer is the one rotation; then the usual 14 minutes.
    expect(refreshes(m)).toBe(5);
    expect(getSession().status).toBe('signed-in');
    await vi.advanceTimersByTimeAsync(13 * minute);
    expect(refreshes(m)).toBe(5);
  });

  it('keeps the session through a refresh that failed on the network', async () => {
    mockApi();
    globalThis.fetch = (async () => {
      throw new TypeError('Failed to fetch');
    }) as typeof fetch;
    keep();
    await vi.advanceTimersByTimeAsync(10 * minute);
    expect(getSession().status).toBe('signed-in');
  });
});
