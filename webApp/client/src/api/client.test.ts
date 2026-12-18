import { describe, expect, it } from 'vitest';
import { mockApi, signedIn } from '../test/mockApi';
import { api, configureSession, core, getSession, loadSession, signOut, video } from './client';

describe('the session', () => {
  it('names its session on every request and sends no Authorization header', async () => {
    configureSession('admin');
    const m = mockApi();
    await core.GET('/me');
    await video.GET('/admin/status');
    await api.GET('/admin/status');
    expect(m.calls.map((c) => c.path)).toEqual(['/core/v1/me', '/api/v1/admin/status', '/v1/admin/status']);
    for (const c of m.calls) {
      expect(c.headers.get('X-MediaVault-Session')).toBe('admin');
      expect(c.headers.get('Authorization')).toBeNull();
    }
  });

  it('refreshes once and repeats the calls that found the access token expired', async () => {
    let fresh = false;
    const m = mockApi({
      'GET /core/v1/me': () => (fresh ? { body: {} } : { status: 401, body: { code: 'unauthenticated' } }),
      'GET /api/v1/admin/status': () => (fresh ? { body: {} } : { status: 401, body: { code: 'unauthenticated' } }),
      'POST /core/v1/auth/refresh': () => {
        fresh = true;
        return { body: { access_token: '', refresh_token: '' } };
      },
    });
    const [a, b] = await Promise.all([video.GET('/admin/status'), video.GET('/admin/status')]);
    expect(a.response.status).toBe(200);
    expect(b.response.status).toBe(200);
    expect(m.find('POST', '/core/v1/auth/refresh')).toHaveLength(1);
  });

  it('signs the page out when the refresh is refused', async () => {
    signedIn();
    const no = { status: 401, body: { code: 'unauthenticated' } };
    mockApi({ 'GET /core/v1/me': no, 'GET /api/v1/admin/status': no, 'POST /core/v1/auth/refresh': no });
    const r = await video.GET('/admin/status');
    expect(r.response.status).toBe(401);
    expect(getSession()).toMatchObject({ status: 'signed-out', reason: 'expired' });
  });

  it('never refreshes because a sign-in call was refused', async () => {
    const m = mockApi({ 'POST /core/v1/auth/email/verify': { status: 401, body: { code: 'invalid_email_code' } } });
    await core.POST('/auth/email/verify', { body: { request_id: 'r', email: 'a@example.test', code: '12345678', device: { name: 'x', platform: 'other', app_version: 'web' } } as never });
    expect(m.find('POST', '/core/v1/auth/refresh')).toHaveLength(0);
  });

  it('learns who is signed in, and reads a 401 as signed out', async () => {
    mockApi();
    await loadSession();
    expect(getSession().user?.display_name).toBe('Avery Admin');
    const no = { status: 401, body: { code: 'unauthenticated' } };
    mockApi({ 'GET /core/v1/me': no, 'POST /core/v1/auth/refresh': no });
    await loadSession();
    expect(getSession().status).toBe('signed-out');
  });

  it('reports a server that cannot be asked as an error, not as signed out', async () => {
    mockApi({ 'GET /core/v1/me': { status: 503, body: {} } });
    await loadSession();
    expect(getSession().status).toBe('error');
  });

  it('signs out at the server', async () => {
    signedIn();
    const m = mockApi({ 'POST /core/v1/auth/sign-out': { status: 204 } });
    await signOut();
    expect(m.find('POST', '/core/v1/auth/sign-out')).toHaveLength(1);
    expect(getSession()).toMatchObject({ status: 'signed-out', reason: 'signed-out' });
  });

  it('rotates nothing when another tab renewed the cookies meanwhile', async () => {
    let calls = 0;
    // The first try went out with the old access cookie; by the time this
    // page holds the lock another tab has refreshed, and the probe works.
    const m = mockApi({ 'GET /api/v1/admin/status': () => (++calls === 1 ? { status: 401, body: { code: 'unauthenticated' } } : { body: {} }) });
    const r = await video.GET('/admin/status');
    expect(r.response.status).toBe(200);
    expect(m.find('GET', '/core/v1/me')).toHaveLength(1);
    expect(m.find('POST', '/core/v1/auth/refresh')).toHaveLength(0);
  });
});
