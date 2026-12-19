import createClient from 'openapi-fetch';
import type { components as AudioComponents, paths as AudioPaths } from './audio';
import type { components as CoreComponents, paths as CorePaths } from './core';
import type { components as VideoComponents, paths as VideoPaths } from './video';

/** Schemas of the music, audiobook and podcast API (/v1). */
export type Schemas = AudioComponents['schemas'];
/** Schemas of the video API (/api/v1). */
export type Video = VideoComponents['schemas'];
/** Schemas of the core API (/core/v1). */
export type Core = CoreComponents['schemas'];

/** Which of the server's two browser sessions this page uses. */
export type SessionName = 'admin' | 'app';

let sessionName: SessionName = 'app';

/** Called once by each page's entry point, before anything is fetched. */
export function configureSession(name: SessionName): void {
  sessionName = name;
}

export interface SessionState {
  /** error: the server could not be asked (network, 5xx); retry offered. */
  status: 'unknown' | 'signed-in' | 'signed-out' | 'error';
  user?: Core['User'];
  /** Why the last session ended, shown on the sign-in screen. */
  reason: '' | 'expired' | 'signed-out';
  error?: string;
}

let state: SessionState = { status: 'unknown', reason: '' };
const listeners = new Set<() => void>();

export function getSession(): SessionState {
  return state;
}
export function subscribeSession(fn: () => void): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}
export function setSession(next: Partial<SessionState>): void {
  state = { ...state, ...next };
  listeners.forEach((fn) => fn());
}

/** The fetch used by every call; tests replace globalThis.fetch. */
const doFetch = (input: Request) => globalThis.fetch(input);

/**
 * The server keeps this page's tokens in HttpOnly cookies. The header says
 * which session the request belongs to, and is also what stops another site
 * from making the browser send it.
 */
function withSession(req: Request): Request {
  const out = new Request(req);
  out.headers.set('X-MediaVault-Session', sessionName);
  return out;
}

/**
 * How a refresh ended: refused is the server's 401 (the session is over);
 * failed is anything else (network, 429, 5xx), after which it still is.
 */
type Refreshed = 'ok' | 'refused' | 'failed';

let refreshing: Promise<Refreshed> | undefined;
/**
 * When the access token expires by this browser's clock: undefined until a
 * refresh on this page says, null when the last one did not say usably.
 */
let accessExpiresAt: number | null | undefined;

/** The lock every tab of this origin takes around a refresh. */
export const refreshLock = 'mediavault-refresh';

/**
 * Why a refresh is made: the server answered 401 (expired), or a playing
 * element renews the token before it runs out (ahead).
 */
export type RefreshReason = 'expired' | 'ahead';

/**
 * Sends the refresh and reads its answer. Every tab of the origin shares the
 * cookies, and a rotated refresh token presented again is a reuse that
 * ends the session, so tabs take turns: the lock is held until the answer
 * (and the cookies it sets) is in, and the next tab then sends the new
 * token. A rotation also replaces the access token every tab is using, so
 * a tab that met a 401 first asks whether another tab has renewed the
 * cookies meanwhile, and rotates only if not.
 */
async function refreshOnce(reason: RefreshReason): Promise<Refreshed> {
  return await navigator.locks.request(refreshLock, async (): Promise<Refreshed> => {
    if (reason === 'expired') {
      const probe = await doFetch(withSession(new Request(new URL('/core/v1/me', window.location.origin), { credentials: 'same-origin' })));
      await probe.text().catch(() => '');
      if (probe.ok) return 'ok';
    }
    const r = await doFetch(withSession(new Request(new URL('/core/v1/auth/refresh', window.location.origin), { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: '{}' })));
    if (!r.ok) {
      await r.text().catch(() => '');
      return r.status === 401 ? 'refused' : 'failed';
    }
    // The server's clock may differ from ours: keep only the lifetime.
    const t = (await r.json().catch(() => ({}))) as Partial<Core['TokenSet']>;
    const lifetime = typeof t.access_expires_at === 'number' && typeof t.server_time === 'number' ? t.access_expires_at - t.server_time : NaN;
    accessExpiresAt = lifetime > 0 ? Date.now() + lifetime : null;
    return 'ok';
  });
}

/** Rotates the tokens once, however many calls found theirs expired. */
function refresh(reason: RefreshReason): Promise<Refreshed> {
  refreshing ??= refreshOnce(reason)
    .catch(() => 'failed' as const)
    .finally(() => {
      refreshing = undefined;
    });
  return refreshing;
}

/**
 * Refreshes the session, signing the page out only when the server refuses
 * the refresh: a server or network that could not answer ends nothing.
 */
export async function refreshSession(reason: RefreshReason = 'expired'): Promise<Refreshed> {
  const r = await refresh(reason);
  if (r === 'refused' && state.status === 'signed-in') setSession({ status: 'signed-out', user: undefined, reason: 'expired' });
  if (r === 'ok') refreshedListeners.forEach((fn) => fn());
  return r;
}

const refreshedListeners = new Set<() => void>();

/** Calls fn after each refresh that worked: what failed for want of one can go again. */
export function onRefreshed(fn: () => void): () => void {
  refreshedListeners.add(fn);
  return () => refreshedListeners.delete(fn);
}

/** Waits before retrying a refresh, or a write, that could not be answered. */
export const retryWaits = [5_000, 15_000, 60_000];

/** How long before the access token expires a playing element refreshes it. */
const refreshAhead = 60_000;
/** The least time between two refreshes a playing element makes. */
const refreshFloor = 30_000;

/**
 * Keeps the access cookie valid while a media element plays: nothing else
 * refreshes it while only the element fetches. Without a known expiry (the
 * page was loaded with a session) it refreshes at once to learn one; when
 * the server gives none it can use, it stops and leaves the refresh on a
 * 401 to do the work. Returns the function that stops it.
 */
export function keepSessionFresh(): () => void {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let stopped = false;
  const schedule = () => {
    if (stopped || !accessExpiresAt) return;
    timer = setTimeout(run, Math.max(refreshFloor, accessExpiresAt - refreshAhead - Date.now()));
  };
  let failures = 0;
  const run = () =>
    void refreshSession('ahead').then((r) => {
      if (r === 'ok') {
        failures = 0;
        schedule();
      } else if (r === 'failed' && !stopped) {
        timer = setTimeout(run, retryWaits[Math.min(failures++, retryWaits.length - 1)]);
      }
    });
  if (accessExpiresAt === undefined) timer = setTimeout(run, 0);
  else schedule();
  return () => {
    stopped = true;
    clearTimeout(timer);
  };
}

const signInPath = /\/core\/v1\/auth\/(oidc|email|passkey|refresh|pair\/(start|poll))/;

/**
 * Sends one API request with the session. An expired access token is
 * refreshed and the request repeated once; when the server refuses the
 * refresh, the page is signed out.
 */
export async function sessionFetch(input: Request): Promise<Response> {
  const again = input.clone();
  const res = await doFetch(withSession(input));
  if (res.status !== 401 || signInPath.test(new URL(input.url).pathname)) return res;
  if ((await refreshSession()) === 'ok') return doFetch(withSession(again));
  return res;
}

const origin = window.location.origin;
const options = { credentials: 'same-origin' as const, fetch: sessionFetch };

/** Typed clients, one per API. */
export const core = createClient<CorePaths>({ baseUrl: `${origin}/core/v1`, ...options });
export const video = createClient<VideoPaths>({ baseUrl: `${origin}/api/v1`, ...options });
export const api = createClient<AudioPaths>({ baseUrl: `${origin}/v1`, ...options });

/** A problem answer from an API. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly requestId: string,
    readonly detail = '',
  ) {
    super(code);
  }
  /** The route is not on this server (music, audiobooks and podcasts can be off). */
  get notAvailable(): boolean {
    return this.status === 404 && this.code === 'not_found';
  }
}

/** Unwraps an openapi-fetch result, throwing ApiError on any error status. */
export function unwrap<T>(res: { data?: T; error?: unknown; response: Response }): T {
  // A 204 has no body: return null (never undefined, which useAction uses
  // to mean the call failed).
  if (res.response.ok) return (res.data ?? null) as T;
  const e = (res.error ?? {}) as { code?: string; request_id?: string; detail?: string };
  throw new ApiError(res.response.status, e.code ?? `http_${res.response.status}`, res.response.headers.get('X-Request-ID') ?? e.request_id ?? '', e.detail);
}

/** A fresh RFC 9562 v4 UUID for Idempotency-Key. */
export function uuid(): string {
  return crypto.randomUUID();
}

/**
 * Asks the server who is signed in. 401 means signed out; anything else
 * that fails is an error state with a retry, never an endless "Loading…".
 */
export async function loadSession(): Promise<void> {
  try {
    const r = await core.GET('/me');
    if (r.response.ok && r.data) setSession({ status: 'signed-in', user: r.data, reason: '', error: undefined });
    else if (r.response.status === 401) setSession({ status: 'signed-out', user: undefined, error: undefined });
    else setSession({ status: 'error', error: `The server answered ${r.response.status}.` });
  } catch {
    setSession({ status: 'error', error: 'The server could not be reached.' });
  }
}

export async function signOut(): Promise<void> {
  const r = await core.POST('/auth/sign-out').catch(() => undefined);
  if (r && !r.response.ok && r.response.status !== 401) {
    setSession({ status: 'error', error: 'Sign-out could not be confirmed. Check your session and retry.' });
    return;
  }
  setSession({ status: 'signed-out', user: undefined, reason: 'signed-out' });
}

/** The session this page was configured with. */
export function currentSession(): SessionName {
  return sessionName;
}
