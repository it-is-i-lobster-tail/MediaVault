import { describe, expect, it } from 'vitest';
import { api, ApiError, fetchQr, getSession, loadSession, setSession, signIn, signOut, unwrap } from './client';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('generated client', () => {
  it('calls the console relay under /api with contract paths', async () => {
    signedIn();
    const m = mockApi();
    const data = unwrap(await api.GET('/admin/accounts'));
    expect(data.accounts.map((a) => a.id)).toEqual(['alice', 'bob', 'operator']);
    expect(m.calls[0]!.path).toBe('/api/admin/accounts');
  });

  it('serializes path and query parameters', async () => {
    signedIn();
    const m = mockApi({ 'GET /api/admin/accounts/:id': { body: { account: fx.alice, devices: [] } } });
    await api.GET('/admin/accounts/{id}', { params: { path: { id: 'alice' } } });
    await api.GET('/admin/audit', { params: { query: { q: 'a b&c', limit: 5 } } });
    expect(m.calls[0]!.path).toBe('/api/admin/accounts/alice');
    expect(m.calls[1]!.query.get('q')).toBe('a b&c');
    expect(m.calls[1]!.query.get('limit')).toBe('5');
  });

  it('sends the CSRF token on state-changing requests only', async () => {
    signedIn();
    const m = mockApi({ 'POST /api/admin/accounts': { status: 201, body: { account: fx.alice } } });
    await api.GET('/admin/status');
    await api.POST('/admin/accounts', { body: { display_name: 'Alice' } });
    expect(m.calls[0]!.headers.get('X-CSRF-Token')).toBeNull();
    expect(m.calls[1]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
    expect(m.calls[1]!.headers.get('Content-Type')).toBe('application/json');
  });

  it('signs out locally on 401 and records why', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/status': { status: 401, body: { code: 'signed_out', request_id: '' } } });
    await expect(api.GET('/admin/status').then(unwrap)).rejects.toBeInstanceOf(ApiError);
    expect(getSession().status).toBe('signed-out');
    expect(getSession().reason).toBe('expired');
    expect(getSession().csrf).toBe('');
  });

  it('unwrap turns problems into ApiError and spots planned routes', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/scans': { status: 409, body: { code: 'scan_in_progress', request_id: 'f'.repeat(32) }, headers: { 'X-Request-ID': 'e'.repeat(32) } } });
    const err = await api.GET('/admin/scans').then(unwrap).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).code).toBe('scan_in_progress');
    expect((err as ApiError).requestId).toBe('e'.repeat(32));
    expect((err as ApiError).notAvailable).toBe(false);
    const nf = await api.GET('/admin/libraries').then(unwrap).catch((e: unknown) => e);
    expect((nf as ApiError).notAvailable).toBe(true);
  });

  it('passes the Idempotency-Key header through', async () => {
    signedIn();
    const m = mockApi({ 'POST /api/admin/podcasts/sources': { status: 201, body: fx.podcastSources.sources[0] } });
    await api.POST('/admin/podcasts/sources', { body: { id: 'x', library_id: 'books', title: 'X', mode: 'bundle' }, params: { header: { 'Idempotency-Key': '123e4567-e89b-42d3-a456-426614174000' } } });
    expect(m.calls[0]!.headers.get('Idempotency-Key')).toBe('123e4567-e89b-42d3-a456-426614174000');
  });
});

describe('session endpoints', () => {
  it('loads an existing session', async () => {
    setSession({ status: 'unknown' });
    mockApi();
    await loadSession();
    expect(getSession()).toMatchObject({ status: 'signed-in', csrf: 'csrf-token-1', tag: 'abcd1234abcd1234' });
  });

  it('is signed out when the console has no session', async () => {
    setSession({ status: 'unknown' });
    mockApi({ 'GET /auth/session': { status: 401, body: { code: 'signed_out' } } });
    await loadSession();
    expect(getSession().status).toBe('signed-out');
  });

  it('signs in with a JSON body and no CSRF token', async () => {
    setSession({ status: 'signed-out', csrf: '' });
    const m = mockApi({ 'POST /auth/signin': { body: fx.sessionInfo } });
    expect(await signIn('s'.repeat(40))).toEqual({ ok: true });
    expect(m.calls[0]!.body).toEqual({ secret: 's'.repeat(40) });
    expect(getSession().status).toBe('signed-in');
  });

  it('reports lockouts with Retry-After', async () => {
    mockApi({ 'POST /auth/signin': { status: 429, body: { code: 'signin_locked' }, headers: { 'Retry-After': '60' } } });
    expect(await signIn('x'.repeat(40))).toEqual({ ok: false, code: 'signin_locked', retryAfter: 60 });
  });

  it('signs out with the CSRF token', async () => {
    signedIn();
    const m = mockApi({ 'POST /auth/signout': { status: 204 } });
    await signOut();
    expect(m.calls[0]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
    expect(getSession()).toMatchObject({ status: 'signed-out', reason: 'signed-out' });
  });

  it('asks the console to draw QR codes', async () => {
    signedIn();
    const m = mockApi({ 'POST /console/qr': { body: { version: 9, size: 61, path: 'M4 4h7v1h-7z' } } });
    expect(await fetchQr('neptone://enroll?v=1')).toEqual({ version: 9, size: 61, path: 'M4 4h7v1h-7z' });
    expect(m.calls[0]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
    expect(m.calls[0]!.body).toEqual({ text: 'neptone://enroll?v=1' });
  });
});
