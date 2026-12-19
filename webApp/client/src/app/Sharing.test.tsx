// Sharing from the media pages: an owner's controls, "Shared with me", and
// view-only titles that play without a way to save them.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn, type Call } from '../test/mockApi';
import { Site } from './Site';

const open = (path: string) => {
  window.history.replaceState(null, '', path);
  return render(<Site />);
};
const page = (items: unknown[], next_cursor: string | null = null) => ({ body: { items, next_cursor } });
const problem = (status: number, code: string, detail?: string) => ({ status, body: { type: 'about:blank', title: code, status, code, ...(detail ? { detail } : {}) } });
const dialog = () => screen.getByRole('alertdialog');
const endOf = (y: number, m: number, d: number) => new Date(y, m - 1, d + 1).getTime();

const lib = fx.ownLibrary;
const film = { id: 'f0000000-0000-4000-8000-000000000001', library_id: lib.id, kind: 'movie', title: 'Harbour Lights', sort_title: 'Harbour Lights', child_count: 0, added_at: 1, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 }, genres: [], studios: [], people: [], external_ids: {}, versions: [], extras: [] };
const track = { id: 't'.repeat(32), title: 'Night Song', track_number: 1, duration_ms: 180_000, available: true };
const album = (can_download: boolean | undefined, library_id = 'music') => ({
  album: { id: 'a'.repeat(32), library_id, title: 'Shoreline', album_artist: { id: 'r'.repeat(32), name: 'The Lanterns' }, year: 2019, track_count: 1, artwork_hash: null, ...(can_download === undefined ? {} : { can_download }) },
  tracks: [track],
});

/** The routes of a library page the signed-in user owns, with its shares. */
function ownerRoutes(shares: () => Core['Share'][] = () => []) {
  return {
    'GET /core/v1/libraries': page([fx.sharedLibrary, lib]),
    'GET /api/v1/items': page([]),
    'GET /core/v1/shares': () => page(shares()),
    'GET /core/v1/share-recipients': { body: fx.recipients },
  };
}

async function openShareDialog() {
  await userEvent.click(await screen.findByRole('button', { name: 'Share…' }));
  return dialog();
}

let logged: ReturnType<typeof vi.spyOn>[] = [];
beforeEach(() => {
  signedIn();
  logged = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k));
});
afterEach(() => {
  // Unmount first, so a failed console check cannot leave this test's tree
  // behind for the next one (duplicate landmarks, a second dialog).
  cleanup();
  expect(logged.flatMap((s) => s.mock.calls)).toEqual([]);
});

/** Lets the recipient search's pause (250 ms) run out inside act, so its
 * update never lands between steps of a slow test. */
const settleSearch = () => act(async () => void (await new Promise((r) => setTimeout(r, 300))));

describe('sharing a library', () => {
  it('with one user, to view, without an end', async () => {
    let shares: Core['Share'][] = [];
    const m = mockApi({
      ...ownerRoutes(() => shares),
      'POST /core/v1/shares': (c: Call) => {
        shares = [fx.share];
        return { status: 201, body: { ...fx.share, ...(c.body as object) } };
      },
    });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    expect(within(d).getByRole('heading', { name: 'Share Home Films' })).toBeTruthy();
    await userEvent.selectOptions(await within(d).findByRole('combobox', { name: 'User' }), 'Vic Viewer');
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(m.find('POST', '/core/v1/shares').map((c) => c.body)).toEqual([{ resource: { kind: 'library', id: lib.id }, grantee: { kind: 'user', user_id: fx.viewerUser.id }, action: 'view' }]);
    const row = (await screen.findByRole('cell', { name: 'Vic Viewer' })).closest('tr')!;
    expect(within(row).getByText('View only')).toBeTruthy();
    expect(within(row).getByText('Never')).toBeTruthy();
    const listed = m.find('GET', '/core/v1/shares');
    expect(listed.every((c) => c.query.get('library_id') === lib.id && c.query.get('resource_kind') === 'library' && c.query.get('resource_id') === lib.id)).toBe(true);
  });

  it('with everyone, to download, until a day', async () => {
    const m = mockApi({ ...ownerRoutes(), 'POST /core/v1/shares': { status: 201, body: fx.share } });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(within(d).getByRole('radio', { name: 'Everyone on this server' }));
    expect(within(d).queryByRole('combobox', { name: 'User' })).toBeNull();
    await userEvent.click(within(d).getByRole('radio', { name: 'View and download' }));
    fireEvent.change(within(d).getByLabelText('Ends after (optional)'), { target: { value: '2031-03-02' } });
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(m.find('POST', '/core/v1/shares')[0]!.body).toEqual({ resource: { kind: 'library', id: lib.id }, grantee: { kind: 'everyone' }, action: 'download', expires_at: endOf(2031, 3, 2) });
  });

  it('finds the library on a later page of core’s list', async () => {
    const m = mockApi({ ...ownerRoutes(), 'GET /core/v1/libraries': (c: Call) => (c.query.get('cursor') === 'p2' ? page([lib]) : page([fx.sharedLibrary], 'p2')) });
    open(`/video/libraries/${lib.id}`);
    expect(await screen.findByRole('button', { name: 'Share…' })).toBeTruthy();
    expect(m.find('GET', '/core/v1/libraries').map((c) => c.query.get('cursor') ?? '')).toEqual(['', 'p2']);
  });
});

describe('sharing a title', () => {
  it('a film with one user, to download, until a day', async () => {
    const m = mockApi({ ...ownerRoutes(), [`GET /api/v1/items/${film.id}`]: { body: film }, 'POST /core/v1/shares': { status: 201, body: fx.share } });
    open(`/video/items/${film.id}`);
    const d = await openShareDialog();
    expect(within(d).getByRole('heading', { name: 'Share Harbour Lights' })).toBeTruthy();
    await userEvent.selectOptions(await within(d).findByRole('combobox', { name: 'User' }), 'Vic Viewer');
    await userEvent.click(within(d).getByRole('radio', { name: 'View and download' }));
    fireEvent.change(within(d).getByLabelText('Ends after (optional)'), { target: { value: '2031-12-31' } });
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    await waitFor(() => expect(m.find('POST', '/core/v1/shares')).toHaveLength(1));
    expect(m.find('POST', '/core/v1/shares')[0]!.body).toEqual({ resource: { kind: 'title', id: film.id }, grantee: { kind: 'user', user_id: fx.viewerUser.id }, action: 'download', expires_at: endOf(2031, 12, 31) });
    // The title's shares, not the library's.
    expect(m.find('GET', '/core/v1/shares').every((c) => c.query.get('resource_kind') === 'title' && c.query.get('resource_id') === film.id)).toBe(true);
  });

  it('a series with everyone, to view, without an end', async () => {
    const m = mockApi({ ...ownerRoutes(), 'GET /api/v1/items/series-1': { body: { ...film, id: 'series-1', kind: 'series', title: 'Tides' } }, 'POST /core/v1/shares': { status: 201, body: fx.share } });
    open('/video/items/series-1');
    const d = await openShareDialog();
    await userEvent.click(within(d).getByRole('radio', { name: 'Everyone on this server' }));
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    await waitFor(() => expect(m.find('POST', '/core/v1/shares')).toHaveLength(1));
    expect(m.find('POST', '/core/v1/shares')[0]!.body).toEqual({ resource: { kind: 'title', id: 'series-1' }, grantee: { kind: 'everyone' }, action: 'view' });
  });

  it('an episode is not a title: no sharing on its page', async () => {
    const m = mockApi({ ...ownerRoutes(), 'GET /api/v1/items/ep-1': { body: { ...film, id: 'ep-1', kind: 'episode', parent_id: 'season-1' } } });
    open('/video/items/ep-1');
    await screen.findByRole('heading', { level: 1, name: 'Harbour Lights' });
    await new Promise((r) => setTimeout(r, 30));
    expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
    expect(m.find('GET', '/core/v1/libraries')).toHaveLength(0);
  });
});

describe('changing and revoking', () => {
  it('changes the access and the end, then makes it never end', async () => {
    let current = fx.share;
    const m = mockApi({
      ...ownerRoutes(() => [current]),
      [`PATCH /core/v1/shares/${fx.share.id}`]: (c: Call) => {
        const b = c.body as Core['SharePatch'];
        current = { ...current, action: b.action ?? current.action, expires_at: b.expires_at || null, revision: current.revision + 1 };
        return { body: current };
      },
    });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(await screen.findByRole('button', { name: 'Change the share with Vic Viewer' }));
    let d = dialog();
    expect((within(d).getByRole('radio', { name: 'View only' }) as HTMLInputElement).checked).toBe(true);
    await userEvent.click(within(d).getByRole('radio', { name: 'View and download' }));
    fireEvent.change(within(d).getByLabelText('Ends after (optional)'), { target: { value: '2031-06-01' } });
    await userEvent.click(within(d).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(await screen.findByText('View and download')).toBeTruthy();

    await userEvent.click(screen.getByRole('button', { name: 'Change the share with Vic Viewer' }));
    d = dialog();
    expect((within(d).getByLabelText('Ends after (optional)') as HTMLInputElement).value).toBe('2031-06-01');
    fireEvent.change(within(d).getByLabelText('Ends after (optional)'), { target: { value: '' } });
    await userEvent.click(within(d).getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(m.find('PATCH', `/core/v1/shares/${fx.share.id}`).map((c) => c.body)).toEqual([
      { revision: 3, action: 'download', expires_at: endOf(2031, 6, 1) },
      { revision: 4, action: 'download', expires_at: 0 },
    ]);
    expect(await screen.findByText('Never')).toBeTruthy();
  });

  it('revokes', async () => {
    let shares = [fx.share, { ...fx.share, id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc', grantee: { kind: 'everyone' as const } }];
    const m = mockApi({
      ...ownerRoutes(() => shares),
      [`DELETE /core/v1/shares/${fx.share.id}`]: () => {
        shares = shares.slice(1);
        return { status: 204 };
      },
    });
    open(`/video/libraries/${lib.id}`);
    expect(await screen.findByRole('cell', { name: 'Everyone' })).toBeTruthy();
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke the share with Vic Viewer' }));
    expect(within(dialog()).getByRole('heading', { name: 'Stop sharing with Vic Viewer?' })).toBeTruthy();
    await userEvent.click(within(dialog()).getByRole('button', { name: 'Revoke' }));
    await waitFor(() => expect(screen.queryByRole('cell', { name: 'Vic Viewer' })).toBeNull());
    expect(m.find('DELETE', `/core/v1/shares/${fx.share.id}`)).toHaveLength(1);
    expect(screen.getByRole('cell', { name: 'Everyone' })).toBeTruthy();
  });
});

describe('errors stay in the dialog and say what happened', () => {
  const create = async (answer: ReturnType<typeof problem>) => {
    mockApi({ ...ownerRoutes(), 'POST /core/v1/shares': answer });
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(within(d).getByRole('radio', { name: 'Everyone on this server' }));
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    return within(await screen.findByRole('alertdialog')).findByRole('alert');
  };

  it('409 share_exists', async () => {
    expect((await create(problem(409, 'share_exists'))).textContent).toContain('It is already shared with them.');
  });
  it('403 reshare_not_allowed', async () => {
    expect((await create(problem(403, 'reshare_not_allowed'))).textContent).toContain('You see this through a share, so you cannot share it on.');
  });
  it('403 not_owner', async () => {
    expect((await create(problem(403, 'not_owner'))).textContent).toContain('Only the owner of the library may do this.');
  });
  it('400 invalid_request, with the server’s explanation as text', async () => {
    const alert = await create(problem(400, 'invalid_request', 'expires_at: must be in the future <b>'));
    expect(alert.textContent).toContain('The server refused the request as invalid.');
    const d = dialog();
    expect(within(d).getByText('expires_at: must be in the future <b>').tagName).toBe('BDI');
    expect(d.querySelector('b')).toBeNull();
  });
  it('a user must be chosen before anything is sent', async () => {
    const m = mockApi(ownerRoutes());
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await userEvent.click(within(d).getByRole('button', { name: 'Share' }));
    expect(within(d).getByRole('alert').textContent).toBe('Choose the user to share with.');
    expect(m.find('POST', '/core/v1/shares')).toHaveLength(0);
  });
  it('a 5xx keeps the page signed in and the dialog open', async () => {
    const alert = await create(problem(500, 'internal_error'));
    expect(alert.textContent).toContain('The request failed.');
    expect(screen.getByRole('button', { name: 'Sign out' })).toBeTruthy();
  });
  it('409 share_conflict on a change reads the list again', async () => {
    const m = mockApi({ ...ownerRoutes(() => [fx.share]), [`PATCH /core/v1/shares/${fx.share.id}`]: problem(409, 'share_conflict') });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(await screen.findByRole('button', { name: 'Change the share with Vic Viewer' }));
    const before = m.find('GET', '/core/v1/shares').length;
    await userEvent.click(within(dialog()).getByRole('button', { name: 'Save' }));
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('This share changed since you opened it.');
    await waitFor(() => expect(m.find('GET', '/core/v1/shares').length).toBeGreaterThan(before));
  });
  it('403 not_owner on a revoke', async () => {
    mockApi({ ...ownerRoutes(() => [fx.share]), [`DELETE /core/v1/shares/${fx.share.id}`]: problem(403, 'not_owner') });
    open(`/video/libraries/${lib.id}`);
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke the share with Vic Viewer' }));
    await userEvent.click(within(dialog()).getByRole('button', { name: 'Revoke' }));
    expect((await within(dialog()).findByRole('alert')).textContent).toContain('Only the owner of the library may do this.');
  });
});

describe('shared with me', () => {
  const titleEntry: Core['SharedWithMeEntry'] = { ...fx.sharedWithMe, share_id: 'dddddddd-dddd-4ddd-8ddd-dddddddddddd', resource: { kind: 'title', id: 'a'.repeat(32) }, library: { id: 'music', name: 'Their Music', kind: 'music' }, action: 'download', expires_at: Date.UTC(2031, 0, 2, 12) };

  it('lists what was shared, by whom, the access and the end, a page at a time, with links in', async () => {
    const pages: Record<string, ReturnType<typeof page>> = { '': page([fx.sharedWithMe], 'p2'), p2: page([titleEntry]) };
    const m = mockApi({ 'GET /core/v1/me/shared-with-me': (c: Call) => pages[c.query.get('cursor') ?? '']!, [`GET /v1/albums/${'a'.repeat(32)}`]: { body: album(true) } });
    open('/');
    await userEvent.click(await screen.findByRole('link', { name: 'Shared with me' }));
    const lib = await screen.findByRole('link', { name: 'Their Films' });
    expect(lib.getAttribute('href')).toBe(`/video/libraries/${fx.sharedLibrary.id}`);
    const first = lib.closest('tr')!;
    expect(within(first).getByText('Vic Viewer')).toBeTruthy();
    expect(within(first).getByText('View only')).toBeTruthy();
    expect(within(first).getByText('Never')).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    const title = await screen.findByRole('link', { name: 'Shoreline' });
    expect(title.getAttribute('href')).toBe(`/music/albums/${'a'.repeat(32)}`);
    const second = title.closest('tr')!;
    expect(within(second).getByText('Their Music')).toBeTruthy();
    expect(within(second).getByText('View and download')).toBeTruthy();
    expect(within(second).getByText('2031-01-02 12:00:00 UTC')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.find('GET', '/core/v1/me/shared-with-me').map((c) => c.query.get('cursor') ?? '')).toEqual(['', 'p2']);
    await userEvent.click(title);
    expect(window.location.pathname).toBe(`/music/albums/${'a'.repeat(32)}`);
  });

  it('a title it cannot name still links in', async () => {
    mockApi({ 'GET /core/v1/me/shared-with-me': page([{ ...titleEntry, library: { ...titleEntry.library, kind: 'movies' }, resource: { kind: 'title', id: 'gone' } }]) });
    open('/shared');
    expect((await screen.findByRole('link', { name: 'A title' })).getAttribute('href')).toBe('/video/items/gone');
  });

  it('says so when nothing is shared, and offers a retry when the list fails', async () => {
    mockApi({ 'GET /core/v1/me/shared-with-me': problem(503, 'unavailable') });
    open('/shared');
    expect(await screen.findByRole('button', { name: 'Retry' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Sign out' })).toBeTruthy();
    mockApi();
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Nobody has shared anything with you yet.')).toBeTruthy();
  });
});

describe('no download control', () => {
  // The web pages offer no download: no route a browser can use enforces
  // the download right, so a link would only look like a control.
  const noDownload = () => {
    expect(screen.queryByRole('link', { name: /download/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /download/i })).toBeNull();
    expect(document.querySelector('a[download]')).toBeNull();
  };
  const id = 'a'.repeat(32);

  it('a view-only album still plays', async () => {
    mockApi({ [`GET /v1/albums/${id}`]: { body: album(false) } });
    open(`/music/albums/${id}`);
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    await waitFor(() => expect(document.querySelector('audio')?.getAttribute('src')).toBe(`/v1/music/tracks/${track.id}/audio`));
    noDownload();
  });

  it('nor on titles that may be downloaded: an album, a book, a show and a film', async () => {
    const part = { id: 'p'.repeat(32), index: 0, start_ms: 0, codec: 'mp3', duration_ms: 600_000, media_revision: 'd'.repeat(64), available: true, chapters: [] };
    const book = { id: 'k'.repeat(32), library_id: 'books', title: 'Long Road', author: 'A. Writer', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 600_000, track_count: 1, tracks: [part], can_download: true };
    const episode = { id: 'e'.repeat(32), show_id: 's'.repeat(32), title: 'Pilot', published_at: '2026-01-01T00:00:00Z', duration_ms: 60_000, availability: 'available', completed: false, artwork_hash: null };
    const show = { id: 's'.repeat(32), library_id: 'pods', title: 'Night Shift', publisher: 'Radio', followed: false, refreshed_unix: 1, artwork_hash: null, can_download: true };
    mockApi({
      ...ownerRoutes(),
      [`GET /v1/albums/${id}`]: { body: album(true) },
      [`GET /v1/books/${book.id}`]: { body: book },
      [`GET /v1/shows/${show.id}`]: { body: show },
      [`GET /v1/shows/${show.id}/episodes`]: { body: { episodes: [episode], next_cursor: '' } },
      [`GET /api/v1/items/${film.id}`]: { body: { ...film, can_download: true } },
    });
    for (const path of [`/music/albums/${id}`, `/audiobooks/${book.id}`, `/podcasts/${show.id}`]) {
      const { unmount } = open(path);
      await screen.findByRole('button', { name: 'Play' });
      noDownload();
      unmount();
    }
    open(`/video/items/${film.id}`);
    await screen.findByRole('button', { name: 'Share…' });
    noDownload();
  });
});

describe('only the owner shares', () => {
  it('someone who sees a library through a share gets no share button', async () => {
    const m = mockApi({ 'GET /core/v1/libraries': page([fx.sharedLibrary]), 'GET /api/v1/items': page([]) });
    open(`/video/libraries/${fx.sharedLibrary.id}`);
    await waitFor(() => expect(m.find('GET', '/core/v1/libraries')).toHaveLength(1));
    await screen.findByText('This library is empty.');
    await new Promise((r) => setTimeout(r, 30));
    expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
    expect(screen.queryByRole('heading', { name: 'Sharing' })).toBeNull();
    expect(m.find('GET', '/core/v1/shares')).toHaveLength(0);
  });

  it('nor on a title seen through a share, nor an admin who does not own it', async () => {
    for (const my_role of ['viewer', 'admin'] as const) {
      const m = mockApi({ 'GET /core/v1/libraries': page([{ ...lib, my_role }]), [`GET /api/v1/items/${film.id}`]: { body: film } });
      const { unmount } = open(`/video/items/${film.id}`);
      await screen.findByRole('heading', { level: 1, name: 'Harbour Lights' });
      await waitFor(() => expect(m.find('GET', '/core/v1/libraries')).toHaveLength(1));
      await new Promise((r) => setTimeout(r, 30));
      expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
      unmount();
    }
  });
});

describe('the owner check and the lookups behind it', () => {
  it('a failed library list says sharing is unavailable, and Retry reads it again', async () => {
    let fail = true;
    mockApi({ ...ownerRoutes(), 'GET /core/v1/libraries': () => (fail ? problem(500, 'internal_error') : page([lib])) });
    open(`/video/libraries/${lib.id}`);
    expect((await screen.findByText(/Sharing is unavailable right now/)).getAttribute('role')).toBe('status');
    expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
    fail = false;
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Share…' })).toBeTruthy();
  });

  it('a library list whose cursor repeats ends, with no controls', async () => {
    const m = mockApi({ ...ownerRoutes(), 'GET /core/v1/libraries': page([fx.sharedLibrary], 'again') });
    open(`/video/libraries/${lib.id}`);
    await screen.findByText('This library is empty.');
    await new Promise((r) => setTimeout(r, 50));
    expect(m.find('GET', '/core/v1/libraries').map((c) => c.query.get('cursor') ?? '')).toEqual(['', 'again']);
    expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
  });

  it('typing a name sends one search once the typing pauses', async () => {
    const m = mockApi(ownerRoutes());
    open(`/video/libraries/${lib.id}`);
    const d = await openShareDialog();
    await within(d).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.type(within(d).getByLabelText('Find a user'), 'vic');
    await waitFor(() => expect(m.find('GET', '/core/v1/share-recipients').some((c) => c.query.get('q') === 'vic')).toBe(true));
    expect(m.find('GET', '/core/v1/share-recipients').filter((c) => c.query.has('q')).map((c) => c.query.get('q'))).toEqual(['vic']);
  });

  it('shared with me looks each distinct title up once', async () => {
    const entry = (n: number, kind: 'user' | 'everyone') => ({ ...fx.sharedWithMe, share_id: `e000000${n}-0000-4000-8000-000000000000`, resource: { kind: 'title' as const, id: film.id }, action: kind === 'user' ? ('download' as const) : ('view' as const) });
    const m = mockApi({ 'GET /core/v1/me/shared-with-me': page([entry(1, 'user'), entry(2, 'everyone')]), [`GET /api/v1/items/${film.id}`]: { body: film } });
    open('/shared');
    await waitFor(() => expect(screen.getAllByRole('link', { name: 'Harbour Lights' })).toHaveLength(2));
    expect(m.find('GET', `/api/v1/items/${film.id}`)).toHaveLength(1);
  });
});

describe('audio libraries known only by a label', () => {
  // Audio libraries get core ids later; until then core is never asked.
  const id = 'a'.repeat(32);
  it('make no core libraries call and show no share button', async () => {
    const m = mockApi({
      'GET /v1/albums': { body: { albums: [], next_cursor: '' } },
      'GET /v1/books': { body: { books: [], next_cursor: '' } },
      [`GET /v1/albums/${id}`]: { body: album(true) },
      [`GET /v1/books/${'k'.repeat(32)}`]: { body: { id: 'k'.repeat(32), library_id: 'books', title: 'Long Road', author: 'A. Writer', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 0, track_count: 0 } },
      [`GET /v1/shows/${'s'.repeat(32)}`]: { body: { id: 's'.repeat(32), library_id: 'pods', title: 'Night Shift', publisher: 'Radio', followed: false, refreshed_unix: 1, artwork_hash: null } },
      [`GET /v1/shows/${'s'.repeat(32)}/episodes`]: { body: { episodes: [], next_cursor: '' } },
    });
    const pages: [string, string][] = [
      ['/music/libraries/family', 'Albums'],
      ['/audiobooks/libraries/family', 'Books'],
      [`/music/albums/${id}`, 'Tracks'],
      [`/audiobooks/${'k'.repeat(32)}`, 'Parts'],
      [`/podcasts/${'s'.repeat(32)}`, 'Episodes'],
    ];
    for (const [path, section] of pages) {
      const { unmount } = open(path);
      await screen.findByRole('heading', { level: 2, name: section });
      await new Promise((r) => setTimeout(r, 30));
      expect(screen.queryByRole('button', { name: 'Share…' })).toBeNull();
      unmount();
    }
    expect(m.calls.filter((c) => c.path.startsWith('/core/v1/libraries') || c.path.startsWith('/core/v1/shares'))).toEqual([]);
  });
});

describe('axe', () => {
  const run = async () => {
    const r = await axe.run(document.body, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] }, rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    return r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`);
  };

  it('finds nothing on the owner’s sharing section and its dialogs', async () => {
    mockApi(ownerRoutes(() => [fx.share]));
    open(`/video/libraries/${lib.id}`);
    await screen.findByRole('cell', { name: 'Vic Viewer' });
    expect(await run()).toEqual([]);
    await openShareDialog();
    await within(dialog()).findByRole('option', { name: 'Vic Viewer' });
    await settleSearch();
    expect(await run()).toEqual([]);
    await userEvent.click(within(dialog()).getByRole('button', { name: 'Cancel' }));
    await userEvent.click(screen.getByRole('button', { name: 'Change the share with Vic Viewer' }));
    expect(await run()).toEqual([]);
  });

  it('finds nothing on Shared with me with rows', async () => {
    mockApi({ 'GET /core/v1/me/shared-with-me': page([fx.sharedWithMe]) });
    open('/shared');
    await screen.findByRole('link', { name: 'Their Films' });
    expect(await run()).toEqual([]);
  });
});
