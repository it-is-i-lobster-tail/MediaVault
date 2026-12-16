import { render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Security } from './Security';
import { setSession } from '../api/client';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';
import { certTone, daysLeft } from '../format';

describe('Security', () => {
  it('lists server and console certificates with algorithms and days left', async () => {
    signedIn();
    setSession({ credentials: fx.sessionInfo.credentials });
    mockApi();
    render(<Security />);
    const list = await screen.findByRole('list', { name: 'Certificates' });
    const items = within(list).getAllByRole('listitem');
    // Five from the API plus the console's browser and API certificates.
    expect(items).toHaveLength(7);
    const issuing = items.find((i) => i.textContent?.startsWith('Issuing intermediate'))!;
    expect(within(issuing).getByText('10 days left').className).toContain('badge-warn');
    expect(within(issuing).getByText('CN=Neptone issuing CA')).toBeTruthy();
    const browser = items.find((i) => i.textContent?.startsWith('Console (browser)'))!;
    expect(within(browser).getByText('ECDSA P-384')).toBeTruthy();
    expect(within(browser).getByText('console.neptone.test')).toBeTruthy();
    expect(screen.getAllByText('ML-DSA-65').length).toBeGreaterThan(4);
  });

  it('warns about certificates close to expiry', async () => {
    signedIn();
    mockApi();
    render(<Security />);
    const note = await screen.findByText(/The Issuing intermediate certificate expires in 10 d/);
    expect(note.getAttribute('role')).toBe('status');
    expect(note.className).toContain('notice-warn');
  });

  it('shows device counts, soonest expiries, pending renewals and listener limits', async () => {
    signedIn();
    mockApi();
    render(<Security />);
    expect((await screen.findByText('Expired, still active')).previousSibling?.textContent).toBe('1');
    expect(screen.getByText('Revoked').previousSibling?.textContent).toBe('3');
    const soonest = screen.getByRole('table', { name: 'Active devices whose certificates expire soonest' });
    expect(within(soonest).getByText('bob-old')).toBeTruthy();
    expect(within(soonest).getByText('expired').className).toContain('badge-bad');
    const pending = screen.getByRole('table', { name: 'Pending certificate renewals' });
    expect(within(pending).getByText('alice-phone')).toBeTruthy();
    expect(screen.getByText('32 open, 8 new per second')).toBeTruthy();
    expect(screen.getByText('Unknown-code attempts').previousSibling?.textContent).toBe('7');
  });

  it('lists recent security events in words', async () => {
    signedIn();
    mockApi();
    render(<Security />);
    const events = await screen.findByRole('table', { name: 'Recent security events' });
    expect(within(events).getByText('Self-lockout refused').className).toContain('badge-warn');
    expect(within(events).getByText('Enrollment locked after wrong codes')).toBeTruthy();
    expect(within(events).getByText('Device revoked')).toBeTruthy();
    expect(within(events).getByText('abcd1234abcd1234')).toBeTruthy();
  });

  it('is read-only: it only issues GET requests', async () => {
    signedIn();
    const m = mockApi();
    render(<Security />);
    await screen.findByRole('table', { name: 'Recent security events' });
    expect(m.calls.every((c) => c.method === 'GET')).toBe(true);
  });

  it('says when the server does not offer the overview', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/security': { status: 404, body: { code: 'not_found', message: '', request_id: '0'.repeat(32) } } });
    render(<Security />);
    expect(await screen.findByText(/The security overview is part of the API contract/)).toBeTruthy();
  });
});

describe('certificate expiry helpers', () => {
  it('flags within 30 days and past expiry', () => {
    const now = 1_000_000_000;
    expect(certTone(now + 31 * 86400, now)).toBe('ok');
    expect(certTone(now + 29 * 86400, now)).toBe('warn');
    expect(certTone(now, now)).toBe('bad');
    expect(daysLeft(now + 2.5 * 86400, now)).toBe(2);
  });
});
