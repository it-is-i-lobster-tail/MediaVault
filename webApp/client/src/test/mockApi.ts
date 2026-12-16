import { vi } from 'vitest';
import { setSession } from '../api/client';
import * as fx from './fixtures';

export interface Call {
  method: string;
  path: string;
  query: URLSearchParams;
  headers: Headers;
  body: unknown;
}

type Reply = { status?: number; body?: unknown; headers?: Record<string, string> } | ((c: Call) => { status?: number; body?: unknown; headers?: Record<string, string> });

/**
 * Installs a fetch mock with a route table keyed "METHOD /path" (the path the
 * browser requests from the console, e.g. "GET /api/admin/status"). Unknown
 * routes answer 404 not_found, like a planned route on a real server.
 */
export function mockApi(routes: Record<string, Reply> = {}) {
  const calls: Call[] = [];
  const table: Record<string, Reply> = { ...defaults(), ...routes };
  const fn = vi.fn(async (input: Request | string, init?: RequestInit) => {
    const req = typeof input === 'string' ? new Request(new URL(input, 'https://console.test'), init) : input;
    const url = new URL(req.url);
    const text = req.method === 'GET' || req.method === 'HEAD' ? '' : await req.clone().text();
    const call: Call = { method: req.method, path: url.pathname, query: url.searchParams, headers: req.headers, body: text ? JSON.parse(text) : undefined };
    calls.push(call);
    const key = `${req.method} ${url.pathname}`;
    const hit = table[key] ?? Object.entries(table).find(([k]) => matchPattern(k, key))?.[1];
    const r = typeof hit === 'function' ? hit(call) : (hit ?? { status: 404, body: { code: 'not_found', message: 'not found', request_id: '0'.repeat(32) } });
    const status = r.status ?? 200;
    return new Response(status === 204 ? null : JSON.stringify(r.body ?? {}), { status, headers: { 'Content-Type': 'application/json', ...(r.headers ?? {}) } });
  });
  globalThis.fetch = fn as unknown as typeof fetch;
  return { calls, fn, find: (method: string, path: string) => calls.filter((c) => c.method === method && c.path === path) };
}

/** "GET /api/admin/accounts/:id" style patterns. */
function matchPattern(pattern: string, key: string): boolean {
  if (!pattern.includes(':')) return false;
  const re = new RegExp('^' + pattern.replace(/[.*+?^${}()|[\]\\]/g, '\\$&').replace(/\\?:[a-z]+/g, '[^/]+') + '$');
  return re.test(key);
}

function defaults(): Record<string, Reply> {
  return {
    'GET /auth/session': { body: fx.sessionInfo },
    'GET /api/me': { body: fx.me },
    'GET /api/admin/status': { body: fx.status },
    'GET /api/admin/metrics': { body: fx.metrics },
    'GET /api/admin/scans': { body: fx.scans },
    'GET /api/admin/accounts': { body: fx.accounts },
    'GET /api/admin/devices': { body: fx.devices },
    'GET /api/admin/enrollments': { body: fx.enrollments },
    'GET /api/admin/audit': { body: fx.audit },
    'GET /api/admin/podcast-sources': { body: fx.podcastStatus },
    'GET /api/admin/podcast-runs': { body: fx.podcastRuns },
    'GET /api/admin/security': { body: fx.security },
    'GET /api/admin/system': { body: fx.system },
  };
}

export function signedIn() {
  setSession({ status: 'signed-in', csrf: 'csrf-token-1', tag: 'abcd1234abcd1234', expiresAt: '2030-01-01T00:00:00Z', idleTimeoutSeconds: 900, reason: '' });
}
