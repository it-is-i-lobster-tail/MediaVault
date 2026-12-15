import { render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { System, countLabel, ffmpegShort, usage } from './System';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('System', () => {
  it('shows version, build, Go, ffmpeg and uptime', async () => {
    signedIn();
    mockApi();
    render(<System />);
    expect((await screen.findByText('Version', { selector: '.stat-label' })).previousSibling?.textContent).toBe('0.3.0');
    expect(screen.getByText('Build').previousSibling?.textContent).toBe('1773fee0c0de');
    expect(screen.getByText('Go').previousSibling?.textContent).toBe('1.27.5');
    expect(screen.getByText('ffmpeg', { selector: '.stat-label' }).previousSibling?.textContent).toBe('8.0');
    expect(screen.getByText('Uptime').previousSibling?.textContent).toBe('3 d');
  });

  it('shows the database, migration ledger, cache, libraries and backup', async () => {
    signedIn();
    mockApi();
    render(<System />);
    expect((await screen.findByText('Size')).previousSibling?.textContent).toBe('48.0 MiB');
    const ledger = screen.getByRole('table', { name: 'Applied database migrations' });
    expect(within(ledger).getByText('audit paging index and console session')).toBeTruthy();
    expect(screen.getByText('Cache in use: 9.0 GiB of 10.0 GiB (90 %)')).toBeTruthy();
    const libs = screen.getByRole('table', { name: 'Libraries and their media' });
    expect(within(libs).getByText('120 books · 4 albums · 40 music tracks')).toBeTruthy();
    expect(within(libs).getByText('300 episodes · 6 podcast shows')).toBeTruthy();
    expect(screen.getByText('Last backup').previousSibling?.textContent).toBe('60 min ago');
    expect(screen.getByText('neptone.test:8444', { exact: false })).toBeTruthy();
  });

  it('warns when no backup is recorded and when transcoding is not served', async () => {
    signedIn();
    mockApi({ 'GET /api/admin/system': { body: { ...fx.system, transcode: null, backup: { ...fx.system.backup, last_backup_at: null, age_seconds: null } } } });
    render(<System />);
    expect(await screen.findByText('No backup has been recorded.')).toBeTruthy();
    expect(screen.getByText('Downloads and transcoding are not served by this server.')).toBeTruthy();
    expect(screen.getByText('ffmpeg', { selector: '.stat-label' }).previousSibling?.textContent).toBe('not available');
  });

  it('is read-only and never shows secrets', async () => {
    signedIn();
    const m = mockApi();
    const { container } = render(<System />);
    await screen.findByText('Migration ledger');
    expect(m.calls.every((c) => c.method === 'GET')).toBe(true);
    expect(container.textContent).not.toMatch(/BEGIN|PRIVATE|secret:/);
  });
});

describe('system helpers', () => {
  it('formats counts, ffmpeg versions and usage', () => {
    expect(countLabel({ kind: 'books', count: 1 })).toBe('1 book');
    expect(countLabel({ kind: 'music_tracks', count: 1200 })).toBe('1,200 music tracks');
    expect(ffmpegShort('ffmpeg version n7.1-static Copyright')).toBe('n7.1-static');
    expect(ffmpegShort('custom')).toBe('custom');
    expect(usage(5, 10)).toBe(50);
    expect(usage(20, 10)).toBe(100);
    expect(usage(1, 0)).toBe(0);
  });
});
