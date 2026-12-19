import { vi } from 'vitest';
import { setSession, type Core } from '../api/client';
import * as fx from './fixtures';

export interface Call {
  method: string;
  path: string;
  query: URLSearchParams;
  headers: Headers;
  body: unknown;
}

interface Answer {
  status?: number;
  body?: unknown;
  headers?: Record<string, string>;
}
type Reply = Answer | ((c: Call) => Answer);

/**
 * Installs a fetch mock with a route table keyed "METHOD /path" (the path
 * the browser requests, e.g. "GET /v1/admin/status"; ":name" matches one
 * segment). Unknown routes answer 404 not_found, which is also what the
 * music, audiobook and podcast routes answer on a server without them.
 */
export function mockApi(routes: Record<string, Reply> = {}) {
  const calls: Call[] = [];
  const table: Record<string, Reply> = { ...defaults(), ...routes };
  const fn = vi.fn(async (input: Request | string, init?: RequestInit) => {
    const req = typeof input === 'string' ? new Request(new URL(input, window.location.origin), init) : input;
    const url = new URL(req.url);
    const text = req.method === 'GET' || req.method === 'HEAD' ? '' : await req.clone().text();
    const call: Call = { method: req.method, path: url.pathname, query: url.searchParams, headers: req.headers, body: text ? JSON.parse(text) : undefined };
    calls.push(call);
    const key = `${req.method} ${url.pathname}`;
    const hit = table[key] ?? Object.entries(table).find(([k]) => matchPattern(k, key))?.[1];
    const r = typeof hit === 'function' ? hit(call) : (hit ?? { status: 404, body: { code: 'not_found', title: 'not found', status: 404 } });
    const status = r.status ?? 200;
    return new Response(status === 204 ? null : JSON.stringify(r.body ?? {}), { status, headers: { 'Content-Type': 'application/json', ...(r.headers ?? {}) } });
  });
  globalThis.fetch = fn as unknown as typeof fetch;
  return { calls, fn, find: (method: string, path: string) => calls.filter((c) => c.method === method && c.path === path) };
}

function matchPattern(pattern: string, key: string): boolean {
  if (!pattern.includes(':')) return false;
  const re = new RegExp('^' + pattern.replace(/[.*+?^${}()|[\]\\]/g, '\\$&').replace(/\\?:[a-z_]+/g, '[^/]+') + '$');
  return re.test(key);
}

const page = (items: unknown[]) => ({ body: { items, next_cursor: null } });

function defaults(): Record<string, Reply> {
  return {
    'GET /core/v1/me': { body: fx.adminUser },
    'GET /core/v1/server': { body: fx.serverInfo },
    'GET /core/v1/me/devices': page([fx.device]),
    'GET /core/v1/auth/passkeys': page([]),
    'GET /core/v1/me/shared-with-me': page([]),
    'GET /core/v1/shares': page([]),
    'GET /core/v1/share-recipients': page([]),
    'GET /core/v1/admin/edges': page([fx.edge]),
    'GET /core/v1/admin/edges/:edge_id': { body: fx.edge },
    'GET /core/v1/admin/edges/:edge_id/policy': { body: fx.edgePolicy, headers: { ETag: `"${fx.edgePolicy.revision}"` } },
    'GET /core/v1/libraries': page([fx.placedLibrary, fx.filmsLibrary, fx.recordsLibrary]),
    'GET /core/v1/shares': page([]),
    'GET /core/v1/share-recipients': page([fx.viewerRef]),
    'GET /api/v1/admin/status': { body: fx.videoStatus },
    'GET /api/v1/admin/users': page([fx.adminRow, fx.viewerRow]),
    'GET /api/v1/admin/users/:user_id': { body: fx.viewerRow },
    'GET /api/v1/admin/users/:user_id/devices': page([]),
    'GET /api/v1/admin/libraries': page([fx.films]),
    'GET /api/v1/admin/libraries/:library_id': { body: fx.films },
    'GET /api/v1/admin/media-roots': { body: { items: [{ name: 'films' }] } },
    'GET /api/v1/admin/scans': page([]),
    'GET /api/v1/admin/search-indexes': { body: fx.videoSearchIndexes },
    'GET /v1/admin/status': { body: fx.status },
    'GET /v1/admin/metrics': { body: fx.metrics },
    'GET /v1/admin/scans': { body: fx.scans },
    'GET /v1/admin/audit': { body: fx.audit },
    'GET /v1/admin/podcast-sources': { body: fx.podcastStatus },
    'GET /v1/admin/podcast-runs': { body: fx.podcastRuns },
    'GET /v1/admin/system': { body: fx.system },
    'GET /v1/admin/system/search-indexes': { body: fx.audioSearchIndexes },
    'GET /v1/admin/transcodes': { body: fx.transcodes },
    'GET /v1/admin/downloads': { body: fx.downloads },
  };
}

export function signedIn(user: Core['User'] = fx.adminUser) {
  setSession({ status: 'signed-in', user, reason: '' });
}
