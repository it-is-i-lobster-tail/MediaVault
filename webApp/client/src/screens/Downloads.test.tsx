import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
import { Downloads } from './Downloads';
import { mockApi, signedIn } from '../test/mockApi';
import * as fx from '../test/fixtures';

describe('Downloads & transcoding', () => {
  it('falls back to "not available on this server" when the routes answer 404', async () => {
    signedIn();
    const gone = { status: 404, body: { code: 'not_found' } };
    mockApi({ 'GET /v1/admin/transcodes': gone, 'GET /v1/admin/downloads': gone });
    render(<Downloads />);
    expect(await screen.findByText(/Transcoding status needs music, audiobooks and podcasts/)).toBeTruthy();
    expect(await screen.findByText(/The download list needs music, audiobooks and podcasts/)).toBeTruthy();
  });

  it('renders typed mock data when the routes exist', async () => {
    signedIn();
    mockApi({ 'GET /v1/admin/transcodes': { body: fx.transcodes }, 'GET /v1/admin/downloads': { body: fx.downloads } });
    render(<Downloads />);
    expect(await screen.findByText('5.0 GiB / 20.0 GiB')).toBeTruthy();
    const jobs = screen.getByRole('table', { name: 'Transcode jobs' });
    expect(within(jobs).getByText('running')).toBeTruthy();
    const dl = await screen.findByRole('table', { name: 'Device downloads' });
    expect(within(dl).getByText('10/10 ready, 8 held')).toBeTruthy();
    expect(screen.getByText('opus-mp4 + flac-mp4')).toBeTruthy();
    expect(screen.getByText('1 / 4')).toBeTruthy();
    expect(screen.getByText('200.0 GiB')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('warns when the transcoder runs original-only', async () => {
    signedIn();
    mockApi({ 'GET /v1/admin/transcodes': { body: fx.transcodesOriginalOnly }, 'GET /v1/admin/downloads': { body: fx.downloads } });
    render(<Downloads />);
    expect(await screen.findByText('original only')).toBeTruthy();
    expect(screen.getByRole('alert').textContent).toMatch(/only original files are served: opus-caf self-test encode/);
  });

  it('filters by state and account with canonical queries', async () => {
    signedIn();
    const m = mockApi({ 'GET /v1/admin/transcodes': { body: fx.transcodes }, 'GET /v1/admin/downloads': { body: fx.downloads } });
    render(<Downloads />);
    await screen.findByRole('table', { name: 'Device downloads' });
    await userEvent.selectOptions(screen.getByLabelText('Job state'), 'failed');
    await userEvent.selectOptions(screen.getByLabelText('State'), 'stale');
    await userEvent.type(screen.getByLabelText('Account id'), 'alice');
    const t = m.find('GET', '/v1/admin/transcodes').pop()!;
    expect(t.query.get('state')).toBe('failed');
    const d = m.find('GET', '/v1/admin/downloads').pop()!;
    expect(d.query.get('state')).toBe('stale');
    expect(d.query.get('account')).toBe('alice');
    expect(d.query.get('limit')).toBe('50');
  });
});

describe('Media policies', () => {
  it('saves a podcast rule independently and requires confirmation to clear the cache', async () => {
    signedIn();
    const policy = { mode: 'on_demand', profiles: ['64', '32', '24'], rules: [], max_mib: 0, idle_days: 30, file_mib: 0, source_mib: 0 };
    const settings = { shared_mib: 0, music: { ...policy, profiles: ['flac', '160'] }, audiobook: policy, podcast: policy };
    const view = { settings, revision: '', ceiling_bytes: 1073741824, usage: { music: 0, audiobook: 0, podcast: 4096, legacy: 0 } };
    const path = '/v1/admin/transcodes/settings';
    const clear = '/v1/admin/transcodes/clear';
    const m = mockApi({
      ['GET ' + path]: { body: view },
      ['PUT ' + path]: c => {
        Object.assign(view, c.body, { revision: 'saved' });
        return { body: view };
      },
      ['POST ' + clear]: { body: { removed: 1 } },
    });
    render(<Downloads />);
    await userEvent.click(await screen.findByRole('button', { name: /Podcasts ·/ }));
    await userEvent.click(screen.getByText('Add rule'));
    await userEvent.selectOptions(screen.getByLabelText('Target bitrate'), '32');
    const size = screen.getByLabelText('Max cached file (MiB)');
    await userEvent.clear(size);
    await userEvent.type(size, '50');
    await userEvent.click(screen.getByText('Save settings'));
    await screen.findByText('Settings saved.');
    expect(m.find('PUT', path)[0]?.body).toEqual({ revision: '', settings: { ...settings, podcast: { ...policy, file_mib: 50, rules: [{ source: 'flac', encoder: 'aac', profile: '32' }] } } });
    await userEvent.click(screen.getByText('Clear cache for Podcasts'));
    expect(m.find('POST', clear)).toHaveLength(0);
    await userEvent.click(screen.getByText('Clear cache'));
    await screen.findByText('Cache entries removed: 1');
    expect(m.find('POST', clear)[0]?.body).toEqual({ kind: 'podcast' });
  });
});
