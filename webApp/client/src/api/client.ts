import createClient, { type Middleware } from 'openapi-fetch';
import type { components, paths } from './schema';

export type Schemas = components['schemas'];

/** Session state shared by the whole app (one tab, in memory only). */
export interface CredentialStatus {
  not_after: string;
  renewal_due: boolean;
  expired: boolean;
  /** Public certificate details (older consoles omit them). */
  not_before?: string;
  subject?: string;
  issuer?: string;
  names?: string[];
  key_algorithm?: string;
  signature_algorithm?: string;
}

export interface SessionState {
  named?: boolean;
  operator?: string;
  /** error: /auth/session could not be loaded (network, 5xx); retry offered. */
  status: 'unknown' | 'signed-in' | 'signed-out' | 'error';
  csrf: string;
  tag: string;
  expiresAt: string;
  idleTimeoutSeconds: number;
  /** Why the last session ended, shown on the sign-in screen. */
  reason: '' | 'expired' | 'signed-out';
  /** The console's own certificates (browser and API), from the console. */
  credentials?: Record<string, CredentialStatus | null>;
  /** What went wrong when status is error. */
  error?: string;
}

let state: SessionState = { status: 'unknown', csrf: '', tag: '', expiresAt: '', idleTimeoutSeconds: 0, reason: '' };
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

interface SessionInfo {
  operator?: string;
  authenticated: boolean;
  csrf_token: string;
  session_tag: string;
  expires_at: string;
  idle_timeout_seconds: number;
  credentials?: Record<string, CredentialStatus | null>;
}

function applyInfo(info: SessionInfo): void {
  setSession({ status: 'signed-in', operator: info.operator, named: !!info.operator, csrf: info.csrf_token, tag: info.session_tag, expiresAt: info.expires_at, idleTimeoutSeconds: info.idle_timeout_seconds, credentials: info.credentials, reason: '', error: undefined });
}

/** The fetch used by every call; tests replace globalThis.fetch. */
const doFetch = (input: Request | string, init?: RequestInit) => globalThis.fetch(input, init);

const jsonHeaders = (): HeadersInit => ({ 'Content-Type': 'application/json', 'X-CSRF-Token': state.csrf });

/**
 * Loads the session. 401 means signed out; anything else that fails (the
 * console unreachable, a 5xx, a broken body) is an error state with a retry,
 * never an endless "Loading…".
 */
export async function loadSession(): Promise<void> {
  try {
    const r = await doFetch('/auth/session', { credentials: 'same-origin' });
    if (r.ok) applyInfo((await r.json()) as SessionInfo);
    else if (r.status === 401) setSession({ status: 'signed-out', named: r.headers.get('X-Console-Auth') === 'oidc', operator: undefined, csrf: '', tag: '', error: undefined });
    else setSession({ status: 'error', error: `The console answered ${r.status}.` });
  } catch {
    setSession({ status: 'error', error: 'The console could not be reached.' });
  }
}

export type SignInResult = { ok: true } | { ok: false; code: string; retryAfter: number };

export async function signIn(secret: string): Promise<SignInResult> {
  const r = await doFetch('/auth/signin', { method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ secret }) });
  if (r.ok) {
    applyInfo((await r.json()) as SessionInfo);
    return { ok: true };
  }
  const body = (await r.json().catch(() => ({}))) as { code?: string };
  return { ok: false, code: body.code ?? `http_${r.status}`, retryAfter: Number(r.headers.get('Retry-After') ?? 0) };
}

export async function signOut(): Promise<void> {
  const r = await doFetch('/auth/signout', { method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': state.csrf } }).catch(() => undefined);
  if (!r?.ok && r?.status !== 401) {
    setSession({ status: 'error', error: 'Sign-out could not be confirmed. Check your session and retry.' });
    return;
  }
  setSession({ status: 'signed-out', operator: undefined, csrf: '', tag: '', reason: 'signed-out' });
}

export interface QrPath {
  version: number;
  size: number;
  path: string;
}

/** Renders an enrollment payload as a QR code path (drawn by the console). */
export async function fetchQr(text: string): Promise<QrPath> {
  const r = await doFetch('/console/qr', { method: 'POST', credentials: 'same-origin', headers: jsonHeaders(), body: JSON.stringify({ text }) });
  if (r.status === 401) setSession({ status: 'signed-out', csrf: '', reason: 'expired' });
  if (!r.ok) throw new Error(`qr_${r.status}`);
  return (await r.json()) as QrPath;
}

const session: Middleware = {
  onRequest({ request }) {
    if (request.method !== 'GET' && request.method !== 'HEAD') request.headers.set('X-CSRF-Token', state.csrf);
    return request;
  },
  onResponse({ response }) {
    if (response.status === 401) setSession({ status: 'signed-out', csrf: '', tag: '', reason: 'expired' });
    return response;
  },
};

/** Typed client for the console's /api relay (contract paths below /v1). */
export const api = createClient<paths>({ baseUrl: `${window.location.origin}/api`, credentials: 'same-origin', fetch: (req: Request) => doFetch(req) });
api.use(session);

/** A problem from the API or the console relay. */
export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly requestId: string,
  ) {
    super(code);
  }
  /** Planned routes answer 404 until the server implements them. */
  get notAvailable(): boolean {
    return this.status === 404 && this.code === 'not_found';
  }
}

/** Unwraps an openapi-fetch result, throwing ApiError on any error status. */
export function unwrap<T>(res: { data?: T; error?: unknown; response: Response }): T {
  // A 204 has no body: return null (never undefined, which useAction uses
  // to mean the call failed).
  if (res.response.ok) return (res.data ?? null) as T;
  const e = (res.error ?? {}) as { code?: string; request_id?: string };
  throw new ApiError(res.response.status, e.code ?? `http_${res.response.status}`, res.response.headers.get('X-Request-ID') ?? e.request_id ?? '');
}

/** A fresh RFC 9562 v4 UUID for Idempotency-Key. */
export function uuid(): string {
  return crypto.randomUUID();
}


export async function startLogin(): Promise<void> {
  const r = await doFetch('/auth/login', { method: 'POST', credentials: 'same-origin' });
  if (!r.ok) throw new Error('Sign-in unavailable');
  const { redirect } = await r.json() as { redirect: string };
  if (new URL(redirect).protocol !== 'https:') throw new Error('Invalid login URL');
  window.location.assign(redirect);
}

interface BrowserSession {
  tag: string;
  created: string;
  last_used: string;
}

async function sessionRequest(init?: RequestInit) {
  const r = await doFetch('/auth/sessions', { credentials: 'same-origin', ...init });
  if (r.status === 401) setSession({ status: 'signed-out', csrf: '', tag: '', reason: 'expired' });
  if (!r.ok) throw new Error('Could not manage sessions. Refresh and try again.');
  return r;
}

export async function listSessions(): Promise<BrowserSession[]> {
  return (await sessionRequest()).json() as Promise<BrowserSession[]>;
}

export async function revokeSession(tag: string): Promise<void> {
  await sessionRequest({ method: 'POST', headers: jsonHeaders(), body: JSON.stringify({ tag }) });
}
