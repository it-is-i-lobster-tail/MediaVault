import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { App, nav } from '../App';
import { setSession } from '../api/client';
import { mockApi } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('App shell', () => {
  it('shows sign-in when there is no session, then the dashboard after signing in', async () => {
    setSession({ status: 'unknown', reason: '' });
    const m = mockApi({ 'GET /auth/session': { status: 401, body: { code: 'signed_out' } }, 'POST /auth/signin': { body: fx.sessionInfo } });
    render(<App />);
    const input = await screen.findByLabelText('Bootstrap secret');
    expect(input).toHaveProperty('type', 'password');
    await userEvent.type(input, 'x'.repeat(40));
    await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByRole('heading', { level: 1, name: 'Dashboard' })).toBeTruthy();
    expect(m.find('POST', '/auth/signin')[0]!.body).toEqual({ secret: 'x'.repeat(40) });
  });

  it('explains a wrong secret and a lockout without echoing the secret', async () => {
    setSession({ status: 'signed-out', reason: '' });
    let n = 0;
    mockApi({
      'GET /auth/session': { status: 401, body: { code: 'signed_out' } },
      'POST /auth/signin': () => (++n === 1 ? { status: 401, body: { code: 'signin_failed' } } : { status: 429, body: { code: 'signin_locked' }, headers: { 'Retry-After': '30' } }),
    });
    render(<App />);
    const input = screen.getByLabelText('Bootstrap secret');
    await userEvent.type(input, 'wrong-secret-wrong-secret-wrong-secret');
    await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect((await screen.findByRole('alert')).textContent).toBe('That secret is not right.');
    expect((input as HTMLInputElement).value).toBe('');
    await userEvent.type(input, 'another-wrong-secret-another-wrong-secret');
    await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Try again in 30 s');
    expect(document.body.textContent).not.toContain('wrong-secret');
  });

  it('says why the session ended', () => {
    setSession({ status: 'signed-out', reason: 'expired' });
    mockApi({ 'GET /auth/session': { status: 401, body: { code: 'signed_out' } } });
    render(<App />);
    expect(screen.getByRole('status').textContent).toContain('Your session ended');
  });

  it('navigates between all ten sections and marks the current one', async () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
    mockApi();
    render(<App />);
    const navEl = screen.getByRole('navigation', { name: 'Sections' });
    expect(within(navEl).getAllByRole('link')).toHaveLength(10);
    for (const item of nav) {
      await userEvent.click(within(navEl).getByRole('link', { name: item.label }));
      expect(window.location.pathname).toBe(item.to);
      expect(within(navEl).getByRole('link', { name: item.label }).getAttribute('aria-current')).toBe('page');
      expect(await screen.findByRole('heading', { level: 1, name: item.label })).toBeTruthy();
    }
  });

  it('signs out and returns to sign-in', async () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
    const m = mockApi({ 'POST /auth/signout': { status: 204 } });
    render(<App />);
    await screen.findByRole('heading', { level: 1, name: 'Dashboard' });
    await userEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    expect(await screen.findByLabelText('Bootstrap secret')).toBeTruthy();
    expect(m.find('POST', '/auth/signout')).toHaveLength(1);
  });

  it('drops to sign-in when an API call reports the session expired', async () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
    mockApi({ 'GET /api/admin/status': { status: 401, body: { code: 'signed_out' } }, 'GET /auth/session': { status: 401, body: {} } });
    render(<App />);
    expect(await screen.findByLabelText('Bootstrap secret')).toBeTruthy();
    expect(screen.getByRole('status').textContent).toContain('Your session ended');
  });

  it('shows an error with a retry when the session cannot be loaded', async () => {
    setSession({ status: 'unknown', reason: '' });
    let n = 0;
    mockApi({ 'GET /auth/session': () => (++n === 1 ? { status: 502, body: {} } : { body: fx.sessionInfo }) });
    render(<App />);
    expect((await screen.findByRole('alert')).textContent).toContain('The console did not load. The console answered 502.');
    await userEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByRole('heading', { level: 1, name: 'Dashboard' })).toBeTruthy();
  });

  it('shows an error when the console is unreachable', async () => {
    setSession({ status: 'unknown', reason: '' });
    globalThis.fetch = (() => Promise.reject(new TypeError('Failed to fetch'))) as unknown as typeof fetch;
    render(<App />);
    expect((await screen.findByRole('alert')).textContent).toContain('could not be reached');
  });

  it('has a focusable main landmark for the skip link', async () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
    mockApi();
    render(<App />);
    const main = screen.getByRole('main');
    expect(main.id).toBe('main');
    expect(main.tabIndex).toBe(-1);
    expect(screen.getByRole('link', { name: 'Skip to content' }).getAttribute('href')).toBe('#main');
  });

  it('warns when one of the console\'s certificates is due for renewal', () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '', credentials: { api_certificate: { not_after: '2030-01-07T00:00:00Z', renewal_due: true, expired: false }, browser_certificate: null } });
    mockApi();
    render(<App />);
    expect(screen.getByText(/API client certificate expires soon/).textContent).toContain('make console-renew');
    setSession({ credentials: undefined });
  });

  it('shows a not-found screen for unknown paths', () => {
    setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
    mockApi();
    window.history.replaceState(null, '', '/nowhere');
    render(<App />);
    expect(screen.getByRole('heading', { name: 'Not found' })).toBeTruthy();
  });
});

describe('Named operator access', () => {
  it('offers only provider sign-in and fails closed if it cannot start', async () => {
    setSession({ status: 'unknown', reason: '' });
    const m = mockApi({
      'GET /auth/session': { status: 401, headers: { 'X-Console-Auth': 'oidc' } },
      'POST /auth/login': { status: 429 },
    });
    render(<App />);
    await userEvent.click(await screen.findByRole('button', { name: 'Sign in with your provider' }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByLabelText('Bootstrap secret')).toBeNull();
    expect(m.find('POST', '/auth/signin')).toHaveLength(0);
  });

  it('offers revocation for another session and sends the CSRF token', async () => {
    setSession({ status: 'unknown', reason: '' });
    window.history.replaceState(null, '', '/security');
    const current = { tag: fx.sessionInfo.session_tag, created: '2026-01-01T10:00:00Z', last_used: '2026-01-01T10:05:00Z' };
    const m = mockApi({
      'GET /auth/session': { body: { ...fx.sessionInfo, operator: 'alice' } },
      'GET /auth/sessions': { body: [current, { ...current, tag: '1234567812345678' }] },
      'POST /auth/sessions': { status: 204 },
    });
    render(<App />);
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke session 1234567812345678' }));
    expect(screen.queryByRole('button', { name: 'Revoke session ' + current.tag })).toBeNull();
    const request = m.find('POST', '/auth/sessions')[0]!;
    expect(request.headers.get('X-CSRF-Token')).toBe(fx.sessionInfo.csrf_token);
    expect(request.body).toEqual({ tag: '1234567812345678' });
  });
});
