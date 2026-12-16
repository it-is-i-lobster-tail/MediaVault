import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { Dashboard, metricsHighlights } from './Dashboard';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Dashboard', () => {
  it('shows health, library totals, metrics, scans and recent activity', async () => {
    signedIn();
    mockApi();
    render(<Dashboard />);
    expect(await screen.findByText('reachable')).toBeTruthy();
    expect(await screen.findByText('960')).toBeTruthy(); // files across roots
    expect(screen.getByText('Active streams').previousSibling?.textContent).toBe('2');
    expect(await screen.findByText('account.create')).toBeTruthy();
    expect(screen.getByText('manifest_requires_removal_approval')).toBeTruthy();
  });

  it('warns when the issuing certificate is close to expiry', async () => {
    signedIn();
    mockApi();
    render(<Dashboard />);
    const alert = await screen.findByText(/The issuing certificate expires in 10 d/);
    expect(alert.getAttribute('role')).toBe('alert');
  });

  it('warns when no issuing certificate is loaded', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/status': { body: { ...fx.status, issuing_ca_expiry_unix: 0 } } });
    render(<Dashboard />);
    expect(await screen.findByText(/No issuing certificate is loaded/)).toBeTruthy();
  });

  it('flags devices whose certificates expire soon', async () => {
    signedIn();
    mockApi();
    render(<Dashboard />);
    const label = await screen.findByText('Expiring within 14 d');
    expect(label.parentElement?.className).toContain('stat-warn');
  });

  it('shows the API error with its request id when status fails', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/status': { status: 502, body: { code: 'upstream_unavailable' }, headers: { 'X-Request-ID': 'a'.repeat(32) } } });
    render(<Dashboard />);
    const alert = await screen.findByText('The console cannot reach the API.');
    expect(alert.parentElement?.textContent).toContain('a'.repeat(32));
  });

  it('sums route metrics', () => {
    expect(metricsHighlights(fx.metrics)).toEqual({ requests: 15, clientErrors: 1, serverErrors: 1, uptime: 7200 });
  });
});
