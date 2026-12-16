import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { Libraries, removalCommand } from './Libraries';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Libraries', () => {
  it('groups roots by library and degrades when library details are not available', async () => {
    signedIn();
    mockApi();
    render(<Libraries />);
    expect(await screen.findByRole('heading', { name: 'books' })).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'music' })).toBeTruthy();
    expect(await screen.findByText(/Scan history, per-file failures and removal details are not available/)).toBeTruthy();
    // A root waiting for removal approval shows the offline procedure.
    expect(screen.getByText(/A manifest that removes items is waiting for approval/)).toBeTruthy();
    expect(screen.getByText(/-digest <manifest SHA-256>/)).toBeTruthy();
  });

  it('shows history, failures and the exact approval command when the server has them', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/libraries': { body: fx.libraries } });
    render(<Libraries />);
    const cmd = removalCommand('books', 'a'.repeat(64));
    expect(await screen.findByText(cmd)).toBeTruthy();
    expect(screen.getByText(/removes 4 tracks and 1 items/)).toBeTruthy();
    expect(screen.getByText('Scan history (1)')).toBeTruthy();
    expect(screen.getByText((_, el) => el?.tagName === 'LI' && el.textContent === 'Author/Book/03.mp3: probe_failed')).toBeTruthy();
  });

  it('triggers a scan, and explains when on-demand scans are not available', async () => {
    signedIn();
    const m = mockApi({ 'POST /api/admin/libraries/music/scan': { status: 202, body: { ...fx.libraries.libraries[0]!.scan_history[0], state: 'queued' } } });
    render(<Libraries />);
    const music = (await screen.findByRole('heading', { name: 'music' })).closest('section')!;
    await userEvent.click(within(music).getByRole('button', { name: 'Scan now' }));
    expect(await within(music).findByText('Scan queued (queued).')).toBeTruthy();
    expect(m.find('POST', '/api/admin/libraries/music/scan')[0]!.headers.get('X-CSRF-Token')).toBe('csrf-token-1');
    const books = screen.getByRole('heading', { name: 'books' }).closest('section')!;
    await userEvent.click(within(books).getByRole('button', { name: 'Scan now' }));
    expect(await within(books).findByText(/On-demand scans are not available on this server/)).toBeTruthy();
  });

  it('lists unmatched tracks and links one after confirmation', async () => {
    signedIn();
    const m = mockApi({
      'GET /api/admin/libraries/music/unmatched': { body: fx.unmatched },
      'POST /api/admin/libraries/music/links': { body: { track_id: '1'.repeat(32), audio_version: 'b'.repeat(64), audit_id: '2'.repeat(32) } },
    });
    render(<Libraries />);
    const music = (await screen.findByRole('heading', { name: 'music' })).closest('section')!;
    await userEvent.click(within(music).getByRole('button', { name: /Show unmatched tracks/ }));
    expect(await within(music).findByText('Song (Remaster)')).toBeTruthy();
    expect(m.find('GET', '/api/admin/libraries/music/unmatched')[0]!.query.get('limit')).toBe('25');
    await userEvent.click(within(music).getByRole('button', { name: 'Link Song (Remaster) to Song' }));
    const dialog = screen.getByRole('alertdialog', { name: 'Link tracks' });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Link' }));
    expect(await screen.findByText(/Linked “Song \(Remaster\)”/)).toBeTruthy();
    expect(m.find('POST', '/api/admin/libraries/music/links')[0]!.body).toEqual({ track_id: '12121212121212121212121212121212', replaces_track_id: '34343434343434343434343434343434' });
  });

  it('shows the not-available state for unmatched tracks on servers without them', async () => {
    signedIn();
    mockApi();
    render(<Libraries />);
    const music = (await screen.findByRole('heading', { name: 'music' })).closest('section')!;
    await userEvent.click(within(music).getByRole('button', { name: /Show unmatched tracks/ }));
    expect(await within(music).findByText('Not available on this server.')).toBeTruthy();
  });
});
