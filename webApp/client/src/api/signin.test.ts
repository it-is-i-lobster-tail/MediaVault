import { describe, expect, it, vi } from 'vitest';
import { mockApi } from '../test/mockApi';
import { configureSession, getSession } from './client';
import { callbackPath, finishOidc, startOidc } from './signin';

function stubLeave() {
  const assign = vi.fn();
  vi.stubGlobal('location', { ...window.location, origin: window.location.origin, pathname: '/', search: '', assign });
  return assign;
}

describe('identity provider sign-in', () => {
  it('uses a callback of its own for each page', () => {
    expect(callbackPath()).toBe('/auth/callback');
    configureSession('admin');
    expect(callbackPath()).toBe('/admin/auth/callback');
  });

  it('starts with a PKCE challenge and redeems the return with its verifier', async () => {
    configureSession('admin');
    const assign = stubLeave();
    const m = mockApi({
      'POST /core/v1/auth/oidc/start': { body: { authorization_url: 'https://id.example.test/auth?x=1' } },
      'POST /core/v1/auth/oidc/exchange': { body: { access_token: '', refresh_token: '' } },
    });
    await startOidc('/admin/users');
    vi.unstubAllGlobals();
    expect(String(assign.mock.calls[0]![0])).toBe('https://id.example.test/auth?x=1');
    const start = m.find('POST', '/core/v1/auth/oidc/start')[0]!.body as { redirect_uri: string; state: string; code_challenge: string };
    expect(start.redirect_uri).toBe(`${window.location.origin}/admin/auth/callback`);
    expect(start.code_challenge).toMatch(/^[A-Za-z0-9_-]{43}$/);

    const to = await finishOidc(new URLSearchParams({ code: 'one-time', state: start.state }));
    expect(to).toBe('/admin/users');
    const exchange = m.find('POST', '/core/v1/auth/oidc/exchange')[0]!.body as { code: string; code_verifier: string };
    expect(exchange.code).toBe('one-time');
    const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(exchange.code_verifier)));
    expect(btoa(String.fromCharCode(...digest)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')).toBe(start.code_challenge);
    expect(getSession().status).toBe('signed-in');
    // The verifier is gone: the same return cannot be redeemed twice.
    await expect(finishOidc(new URLSearchParams({ code: 'one-time', state: start.state }))).rejects.toThrow(/not started in this tab/);
  });

  it('refuses a return whose state it did not issue', async () => {
    const assign = stubLeave();
    const m = mockApi({ 'POST /core/v1/auth/oidc/start': { body: { authorization_url: 'https://id.example.test/auth' } } });
    await startOidc('/');
    vi.unstubAllGlobals();
    expect(assign).toHaveBeenCalled();
    await expect(finishOidc(new URLSearchParams({ code: 'c', state: 'someone-elses' }))).rejects.toThrow(/not started in this tab/);
    expect(m.find('POST', '/core/v1/auth/oidc/exchange')).toHaveLength(0);
  });

  it('will not leave for an address that is not https', async () => {
    const assign = stubLeave();
    mockApi({ 'POST /core/v1/auth/oidc/start': { body: { authorization_url: 'http://id.example.test/auth' } } });
    await expect(startOidc('/')).rejects.toThrow(/not https/);
    vi.unstubAllGlobals();
    expect(assign).not.toHaveBeenCalled();
  });
});
