import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { announcement, Devices } from './Devices';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

const qr = { version: 9, size: 61, path: 'M4 4h7v1h-7z' };

describe('Devices', () => {
  it('lists active devices with certificate expiry and last seen', async () => {
    signedIn();
    mockApi();
    render(<Devices />);
    const table = await screen.findByRole('table', { name: 'Devices' });
    const row = (await within(table).findByText('alice-phone', { selector: 'td' })).closest('tr')!;
    expect(within(row).getByText('in 5 d').className).toContain('badge-warn');
    expect(within(row).getByText('2 min ago')).toBeTruthy();
    expect(within(row).getByText('3 downloads, 24 files (900.0 MiB)')).toBeTruthy();
    expect(within(table).queryByText('alice-tablet', { selector: 'td' })).toBeNull();
    await userEvent.click(screen.getByLabelText('Show revoked'));
    expect(within(table).getByText('alice-tablet', { selector: 'td' })).toBeTruthy();
  });

  it('starts an enrollment and shows the QR code, payload and a live countdown', async () => {
    signedIn();
    const m = mockApi({ 'POST /api/admin/enrollments': { status: 201, body: fx.created }, 'POST /console/qr': { body: qr } });
    render(<Devices />);
    const form = await screen.findByRole('form', { name: 'Start enrollment' });
    expect((within(form).getByLabelText('Account') as HTMLSelectElement).value).toBe('alice'); // bob is disabled, operator is not a listener
    expect(within(form).queryByRole('option', { name: /Bob/ })).toBeNull();
    await userEvent.type(within(form).getByLabelText('Device label'), 'alice-watch');
    await userEvent.click(within(form).getByRole('button', { name: 'Start enrollment' }));
    expect(await screen.findByRole('img', { name: 'Enrollment QR code for alice-watch' })).toBeTruthy();
    expect(m.find('POST', '/api/admin/enrollments')[0]!.body).toEqual({ account_id: 'alice', device_label: 'alice-watch' });
    expect(m.find('POST', '/console/qr')[0]!.body).toEqual({ text: fx.created.qr_payload });
    expect((screen.getByLabelText(/Enrollment payload/) as HTMLTextAreaElement).value).toBe(fx.created.qr_payload);
    const clock = screen.getByText(/^(10:00|9:5\d)$/);
    // The per-second countdown is hidden from assistive technology and not
    // inside any live region; a separate status announces coarse steps.
    expect(clock.getAttribute('aria-hidden')).toBe('true');
    expect(clock.closest('[aria-live], [role="status"], [role="alert"]')).toBeNull();
    expect(screen.getByText('Enrollment code expires in 10 minutes.').getAttribute('role')).toBe('status');
  });

  it('does not offer to revoke the console\'s own device', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/devices': { body: { devices: [fx.phone, fx.consoleDevice] } } });
    render(<Devices />);
    const table = await screen.findByRole('table', { name: 'Devices' });
    const own = (await within(table).findByText('this console')).closest('tr')!;
    expect(within(own).queryByRole('button', { name: /Revoke/ })).toBeNull();
    expect(await within(table).findByRole('button', { name: 'Revoke alice-phone' })).toBeTruthy();
  });

  it('offers no revoke at all while the console identity is unknown', async () => {
    signedIn();
    mockApi({ 'GET /api/me': { status: 502, body: { code: 'upstream_unavailable' } } });
    render(<Devices />);
    const table = await screen.findByRole('table', { name: 'Devices' });
    await within(table).findByText('alice-phone', { selector: 'td' });
    expect(within(table).queryByRole('button', { name: /Revoke/ })).toBeNull();
  });

  it('announces the countdown at coarse steps only', () => {
    const seen = new Set<string>();
    for (let left = 600; left > 0; left--) seen.add(announcement(left));
    expect([...seen]).toEqual([
      'Enrollment code expires in 10 minutes.',
      'Enrollment code expires in 5 minutes.',
      'Enrollment code expires in 4 minutes.',
      'Enrollment code expires in 3 minutes.',
      'Enrollment code expires in 2 minutes.',
      'Enrollment code expires in 1 minute.',
      'Enrollment code expires in less than 30 seconds.',
    ]);
    expect(announcement(0)).toBe('');
  });

  it('counts down and replaces the code when it expires', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      signedIn();
      mockApi({ 'POST /api/admin/enrollments': { status: 201, body: { ...fx.created, expires_at: Math.floor(Date.now() / 1000) + 3 } }, 'POST /console/qr': { body: qr } });
      render(<Devices />);
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
      await user.type(await screen.findByLabelText('Device label'), 'alice-watch');
      await user.click(screen.getByRole('button', { name: 'Start enrollment' }));
      expect(await screen.findByText(/^0:0[23]$/)).toBeTruthy();
      await act(async () => {
        vi.advanceTimersByTime(4000);
      });
      expect(screen.getByText('This code has expired. Start a new enrollment.')).toBeTruthy();
      expect(screen.queryByLabelText(/Enrollment payload/)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('rejects invalid device labels before calling the API', async () => {
    signedIn();
    const m = mockApi();
    render(<Devices />);
    await userEvent.type(await screen.findByLabelText('Device label'), 'Alice_Phone');
    expect(screen.getByRole('button', { name: 'Start enrollment' })).toHaveProperty('disabled', true);
    expect(m.find('POST', '/api/admin/enrollments')).toHaveLength(0);
  });

  it('explains when the server cannot issue codes', async () => {
    signedIn();
    mockApi({ 'POST /api/admin/enrollments': { status: 503, body: { code: 'issuer_unavailable' } } });
    render(<Devices />);
    await userEvent.type(await screen.findByLabelText('Device label'), 'alice-watch');
    await userEvent.click(screen.getByRole('button', { name: 'Start enrollment' }));
    expect(await screen.findByText('No issuing certificate is loaded, so codes cannot be issued.')).toBeTruthy();
  });

  it('revokes only after the device label is typed exactly', async () => {
    signedIn();
    const m = mockApi({ 'DELETE /api/admin/devices/:id': { status: 204 } });
    render(<Devices />);
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke alice-phone' }));
    const dialog = screen.getByRole('alertdialog', { name: 'Revoke alice-phone?' });
    const confirm = within(dialog).getByRole('button', { name: 'Revoke device' });
    expect(confirm).toHaveProperty('disabled', true);
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'alice-phon');
    expect(confirm).toHaveProperty('disabled', true);
    await userEvent.keyboard('{Enter}');
    expect(m.find('DELETE', `/api/admin/devices/${fx.phone.id}`)).toHaveLength(0);
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'e');
    await userEvent.click(confirm);
    expect(m.find('DELETE', `/api/admin/devices/${fx.phone.id}`)).toHaveLength(1);
    expect(m.find('DELETE', `/api/admin/devices/${fx.phone.id}`)[0]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
  });

  it('cancels a pending enrollment code', async () => {
    signedIn();
    const m = mockApi({ 'DELETE /api/admin/enrollments/:id': { status: 204 } });
    render(<Devices />);
    await userEvent.click(await screen.findByRole('button', { name: 'Cancel code' }));
    expect(m.find('DELETE', '/api/admin/enrollments/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa')).toHaveLength(1);
  });
});
