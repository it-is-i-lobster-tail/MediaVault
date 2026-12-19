import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { configureSession, getSession } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn } from '../test/mockApi';
import { Console } from './Console';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Console />);
}

describe('the admin console', () => {
  beforeEach(() => configureSession('admin'));

  it('shows the sign-in screen to a signed-out browser', async () => {
    const no = { status: 401, body: { code: 'unauthenticated' } };
    mockApi({ 'GET /core/v1/me': no, 'POST /core/v1/auth/refresh': no });
    open('/admin/users');
    expect(await screen.findByRole('button', { name: 'Sign in with your identity provider' })).toBeTruthy();
    expect(screen.queryByRole('navigation')).toBeNull();
  });

  it('gives someone who is not an admin only the setup code', async () => {
    let admin = false;
    const m = mockApi({
      'GET /core/v1/me': () => ({ body: admin ? { ...fx.viewerUser, is_admin: true } : fx.viewerUser }),
      'POST /core/v1/setup/claim': () => {
        admin = true;
        return { status: 204 };
      },
    });
    open('/admin/users');
    expect(await screen.findByRole('heading', { level: 1, name: 'Admins only' })).toBeTruthy();
    expect(within(screen.getByRole('navigation')).queryAllByRole('link')).toHaveLength(0);
    expect(m.find('GET', '/api/v1/admin/users')).toHaveLength(0);
    await userEvent.type(screen.getByLabelText('Setup code'), 'ABCD-EFGH');
    await userEvent.click(screen.getByRole('button', { name: 'Claim' }));
    expect(await screen.findByRole('heading', { level: 1, name: 'Users' })).toBeTruthy();
    expect(m.find('POST', '/core/v1/setup/claim')[0]!.body).toEqual({ code: 'ABCD-EFGH' });
  });

  it('shows the overview with both halves of the server', async () => {
    mockApi();
    open('/admin');
    expect(await screen.findByText('1,234')).toBeTruthy();
    expect(await screen.findByText('Active streams')).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says so when music, audiobooks and podcasts are off, and warns about a dead worker', async () => {
    const gone = { status: 404, body: { code: 'not_found' } };
    mockApi({ 'GET /v1/admin/status': gone, 'GET /api/v1/admin/status': { body: { ...fx.videoStatus, worker: { reachable: false, error: 'connection refused' } } } });
    open('/admin');
    expect(await screen.findByText(/runs without music, audiobooks and podcasts/)).toBeTruthy();
    expect((await screen.findByRole('alert')).textContent).toContain('connection refused');
  });

  it('lists users and opens one', async () => {
    const m = mockApi();
    signedIn();
    open('/admin/users');
    const viewer = await screen.findByRole('link', { name: 'Vic Viewer' });
    expect(screen.queryByRole('columnheader', { name: 'Video libraries' })).toBeNull();
    await userEvent.click(viewer);
    expect(await screen.findByRole('heading', { level: 1, name: 'Vic Viewer' })).toBeTruthy();
    expect(screen.queryByRole('checkbox', { name: /May download video/ })).toBeNull();
    expect(screen.queryByRole('heading', { name: 'Video libraries' })).toBeNull();
    expect(m.find('GET', '/api/v1/admin/libraries')).toHaveLength(0);
    expect(window.location.pathname).toBe(`/admin/users/${fx.viewerUser.id}`);
  });

  it('links a changed file to the track it replaces', async () => {
    const m = mockApi({
      'GET /v1/admin/libraries/books/unmatched': { body: fx.unmatched },
      'POST /v1/admin/libraries/books/links': { body: { track_id: 'a', audio_version: 'b', audit_id: 'c' } },
    });
    signedIn();
    open('/admin/libraries');
    const scans = await screen.findByRole('table', { name: 'Last accepted scan per library folder' });
    const row = within(scans).getAllByText('books')[0]!.closest('tr')!;
    await userEvent.click(within(row).getByRole('button', { name: 'Unmatched tracks' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Song' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Link' }));
    expect(m.find('POST', '/v1/admin/libraries/books/links')[0]!.body).toEqual({ track_id: fx.unmatched.tracks[0]!.track_id, replaces_track_id: '34343434343434343434343434343434' });
    // A scan waiting for approval is named in words.
    expect(screen.getByText(/waits for approval/)).toBeTruthy();
  });

  it('switches an episode to another edition', async () => {
    const id = 'f'.repeat(32);
    const m = mockApi({ [`GET /v1/admin/episodes/${id}/editions`]: { body: fx.editions }, [`POST /v1/admin/episodes/${id}/edition`]: { body: {} } });
    signedIn();
    open('/admin/podcasts');
    expect(await screen.findByText('online')).toBeTruthy();
    await userEvent.type(screen.getByLabelText('Episode id'), id);
    await userEvent.click(screen.getByRole('button', { name: 'Show editions' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Make current' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Make current' }));
    const call = m.find('POST', `/v1/admin/episodes/${id}/edition`)[0]!;
    expect(call.body).toEqual({ edition_id: fx.editions.editions[1]!.edition_id });
    expect(call.headers.get('Idempotency-Key')).toMatch(/^[0-9a-f-]{36}$/);
  });

  it('shows the system page and its request counts', async () => {
    mockApi();
    signedIn();
    open('/admin/system');
    expect(await screen.findByText('0.3.0')).toBeTruthy();
    const routes = await screen.findByRole('table', { name: 'Requests by route' });
    expect(within(routes).getByText('GET /v1/me')).toBeTruthy();
    expect(within(routes).getByText('1 ms mean, 3 ms max')).toBeTruthy();
  });

  it('lists the search indexes of both APIs on the system page', async () => {
    mockApi();
    signedIn();
    open('/admin/system');
    const table = await screen.findByRole('table', { name: 'Search indexes' });
    const row = (name: string) => within(table).getByRole('cell', { name }).closest('tr')!;
    expect(within(row('video')).getByText('ready')).toBeTruthy();
    expect(within(row('video')).getByText('1,500')).toBeTruthy();
    expect(within(row('video')).getByText('3.0 MiB')).toBeTruthy();
    expect(within(row('video')).getByText(/took 850 ms/)).toBeTruthy();
    expect(within(row('video')).getByText(/up to date/)).toBeTruthy();
    expect(within(row('music')).getByText('2 behind')).toBeTruthy();
    expect(within(row('music')).getByText(/2026-12-01 10:00:00 UTC.*took 4\.2 s/)).toBeTruthy();
    expect(within(row('audiobooks')).getByText('building')).toBeTruthy();
    expect(within(row('audiobooks')).getByText('not yet')).toBeTruthy();
    expect(within(row('audiobooks')).getByText(/database is locked/)).toBeTruthy();
    // The index figures are gauges in the metrics too.
    expect(await screen.findByText('search_music_documents')).toBeTruthy();
  });

  it('rebuilds an index through the API that serves it', async () => {
    const m = mockApi({
      'POST /api/v1/admin/search-indexes/video/rebuild': { status: 202, body: fx.videoSearchIndexes.indexes[0] },
      'POST /v1/admin/system/search-indexes/music/rebuild': { status: 202, body: fx.audioSearchIndexes.indexes[0] },
    });
    signedIn();
    open('/admin/system');
    await userEvent.click(await screen.findByRole('button', { name: 'Rebuild video' }));
    expect(await screen.findByText(/Rebuilding the video index/)).toBeTruthy();
    expect(m.find('POST', '/api/v1/admin/search-indexes/video/rebuild')).toHaveLength(1);
    await userEvent.click(screen.getByRole('button', { name: 'Rebuild music' }));
    expect(await screen.findByText(/Rebuilding the music index/)).toBeTruthy();
    expect(m.find('POST', '/v1/admin/system/search-indexes/music/rebuild')).toHaveLength(1);
    // No confirmation: a rebuild leaves searches answering.
    expect(screen.queryByRole('alertdialog')).toBeNull();
    // The table is fetched again after each request.
    expect(m.find('GET', '/api/v1/admin/search-indexes').length).toBeGreaterThanOrEqual(3);
  });

  it('shows the video index when music, audiobooks and podcasts are off', async () => {
    const gone = { status: 404, body: { code: 'not_found' } };
    mockApi({ 'GET /v1/admin/system': gone, 'GET /v1/admin/system/search-indexes': gone });
    signedIn();
    open('/admin/system');
    const table = await screen.findByRole('table', { name: 'Search indexes' });
    expect(within(table).getByRole('cell', { name: 'video' })).toBeTruthy();
    expect(within(table).queryByRole('cell', { name: 'music' })).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('signs out', async () => {
    const m = mockApi({ 'POST /core/v1/auth/sign-out': { status: 204 } });
    open('/admin');
    await userEvent.click(await screen.findByRole('button', { name: 'Sign out' }));
    expect(await screen.findByText(/signed out/i)).toBeTruthy();
    expect(m.find('POST', '/core/v1/auth/sign-out')).toHaveLength(1);
    expect(getSession().status).toBe('signed-out');
  });
});
