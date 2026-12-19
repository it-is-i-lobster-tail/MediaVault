import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, getSession, type Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn, type Call } from '../test/mockApi';
import { Console } from './Console';
import { kindNames, Libraries } from './Libraries';

const problem = (status: number, code: string) => ({ status, body: { type: 'about:blank', title: code, status, code } });

const created = (c: Call): { status: number; body: Core['Library'] } => {
  const b = c.body as Core['LibraryCreate'];
  return { status: 201, body: { ...fx.filmsLibrary, id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc', name: b.name, kind: b.kind, source_mode: 'vault' } };
};

const libraryRow = (name: string) => within(screen.getByRole('table', { name: 'Libraries' })).getByText(name, { selector: 'bdi' }).closest('tr')!;

async function manage(name: string) {
  await userEvent.click(await screen.findByRole('button', { name: `Manage ${name}` }));
  return screen.getByRole('region', { name });
}

const createForm = () => screen.getByRole('region', { name: 'Add a library' });

let logged: unknown[][];
beforeEach(() => {
  configureSession('admin');
  signedIn();
  logged = [];
  for (const level of ['log', 'info', 'warn', 'error', 'debug'] as const) vi.spyOn(console, level).mockImplementation((...a: unknown[]) => void logged.push(a));
});
afterEach(() => {
  vi.restoreAllMocks();
  // Nothing about a library, a user or a path ever reaches the console.
  expect(logged).toEqual([]);
});

describe('the libraries page', () => {
  it('lists every library with its kind, owner and storage', async () => {
    const m = mockApi();
    render(<Libraries />);
    await screen.findByRole('table', { name: 'Libraries' });
    const films = libraryRow('Films');
    expect(within(films).getByText('Films', { selector: 'td:nth-child(2)' })).toBeTruthy();
    expect(within(films).getByText('Avery Admin')).toBeTruthy();
    expect(within(films).getByText('Vault')).toBeTruthy();
    const records = libraryRow('Records');
    expect(within(records).getByText('Music')).toBeTruthy();
    expect(within(records).getByText('Vic Viewer')).toBeTruthy();
    expect(within(records).getByText('Native')).toBeTruthy();
    const call = m.find('GET', '/core/v1/libraries')[0]!;
    expect(call.query.get('all')).toBe('true');
    expect(call.query.get('cursor')).toBeNull();
  });

  it('reads the next page of libraries with Load more', async () => {
    const m = mockApi({
      'GET /core/v1/libraries': (c) => (c.query.get('cursor') === 'p2' ? { body: { items: [fx.recordsLibrary], next_cursor: null } } : { body: { items: [fx.filmsLibrary], next_cursor: 'p2' } }),
    });
    render(<Libraries />);
    const list = await screen.findByRole('region', { name: 'Every library' });
    await within(list).findByText('Films', { selector: 'bdi' });
    await userEvent.click(within(list).getByRole('button', { name: 'Load more' }));
    expect(await within(list).findByText('Records')).toBeTruthy();
    expect(m.find('GET', '/core/v1/libraries').map((c) => c.query.get('cursor'))).toEqual([null, 'p2']);
    expect(m.find('GET', '/core/v1/libraries').every((c) => c.query.get('all') === 'true')).toBe(true);
  });

  for (const kind of Object.keys(kindNames) as Core['LibraryKind'][]) {
    it(`creates a ${kind} library in the vault, owned by the admin`, async () => {
      const m = mockApi({ 'POST /core/v1/libraries': created });
      render(<Libraries />);
      const form = createForm();
      await userEvent.type(within(form).getByLabelText('Name'), ` New ${kind} `);
      await userEvent.selectOptions(within(form).getByLabelText('Kind'), kind);
      // Vault is the only storage offered: the server says nowhere that native creation is on.
      expect((within(form).getByRole('radio', { name: /Vault/ }) as HTMLInputElement).checked).toBe(true);
      expect(within(form).queryByRole('radio', { name: /Native/ })).toBeNull();
      expect(within(form).queryByText(/native/i)).toBeNull();
      await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
      await waitFor(() => expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1));
      expect(m.find('POST', '/core/v1/libraries')[0]!.body).toEqual({ name: `New ${kind}`, kind, source_mode: 'vault' });
      // The new library opens, so its folders can be added.
      expect(await screen.findByRole('region', { name: `New ${kind}` })).toBeTruthy();
    });
  }

  it('offers no Native storage to someone who is not an admin', async () => {
    signedIn(fx.viewerUser);
    mockApi();
    render(<Libraries />);
    const form = createForm();
    await userEvent.selectOptions(within(form).getByLabelText('Kind'), 'music');
    expect((within(form).getByRole('radio', { name: /Vault/ }) as HTMLInputElement).checked).toBe(true);
    expect(within(form).queryByRole('radio', { name: /Native/ })).toBeNull();
  });

  it('creates a library for another owner found by name', async () => {
    const m = mockApi({
      'POST /core/v1/libraries': created,
      'GET /core/v1/share-recipients': (c) => ({ body: { items: c.query.get('q') ? [fx.viewerRef] : [], next_cursor: null } }),
    });
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), 'Kids');
    await userEvent.type(within(form).getByLabelText('Find a user by name'), 'vi');
    await within(form).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(form).getByLabelText('Owner'), 'Vic Viewer');
    await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
    await waitFor(() => expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1));
    expect(m.find('POST', '/core/v1/libraries')[0]!.body).toEqual({ name: 'Kids', kind: 'movies', source_mode: 'vault', owner_id: fx.viewerUser.id });
    expect(m.find('GET', '/core/v1/share-recipients').some((c) => c.query.get('q') === 'vi')).toBe(true);
  });

  for (const code of ['native_disabled', 'native_admin_only', 'source_mode_not_allowed', 'native_root_unknown', 'native_folder_unsuitable', 'folder_already_bound', 'folder_overlaps_binding']) {
    it(`shows ${code} at the storage field`, async () => {
      const status = code === 'native_admin_only' ? 403 : code.startsWith('folder_') || code === 'native_disabled' ? 409 : 422;
      mockApi({ 'POST /core/v1/libraries': problem(status, code) });
      render(<Libraries />);
      const form = createForm();
      await userEvent.type(within(form).getByLabelText('Name'), 'Records');
      await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
      const storage = within(form).getByRole('group', { name: 'Storage' });
      const note = await within(storage).findByRole('alert');
      expect(note.textContent).not.toBe('The request failed.');
      expect(storage.getAttribute('aria-describedby')).toBe(note.id);
      expect(within(storage).getByRole('radio', { name: /Vault/ }).getAttribute('aria-invalid')).toBe('true');
      expect(within(form).getAllByRole('alert')).toHaveLength(1);
    });
  }

  it('shows other create errors under the form, and a 503 keeps the session', async () => {
    mockApi({ 'POST /core/v1/libraries': problem(503, 'unavailable') });
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), 'Records');
    await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
    expect(await within(form).findByRole('alert')).toBeTruthy();
    expect(within(within(form).getByRole('group', { name: 'Storage' })).queryByRole('alert')).toBeNull();
    expect(getSession().status).toBe('signed-in');
  });

  it('shows the storage of an existing library without a control to change it', async () => {
    mockApi();
    render(<Libraries />);
    const detail = await manage('Records');
    expect(within(detail).getByText('Native')).toBeTruthy();
    expect(within(detail).queryByRole('radio')).toBeNull();
    expect(within(detail).queryByRole('combobox', { name: /storage/i })).toBeNull();
    // A music library has no folder route on this server: no picker.
    expect(within(detail).queryByRole('group', { name: 'Add a folder' })).toBeNull();
  });

  it('renames a library', async () => {
    const m = mockApi({ 'PATCH /core/v1/libraries/:library_id': (c) => ({ body: { ...fx.filmsLibrary, ...(c.body as object) } }) });
    render(<Libraries />);
    const detail = await manage('Films');
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Cinema');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    await waitFor(() => expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1));
    expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)[0]!.body).toEqual({ name: 'Cinema' });
  });

  it('transfers a library to another owner after a confirmation', async () => {
    const m = mockApi({ 'PATCH /core/v1/libraries/:library_id': { body: { ...fx.filmsLibrary, owner: fx.viewerRef } } });
    render(<Libraries />);
    const detail = await manage('Films');
    const transfer = within(detail).getByRole('button', { name: 'Transfer' }) as HTMLButtonElement;
    expect(transfer.disabled).toBe(true);
    await within(detail).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
    await userEvent.click(transfer);
    const dialog = screen.getByRole('alertdialog', { name: 'Give Films to Vic Viewer?' });
    expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(0);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Transfer' }));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)[0]!.body).toEqual({ owner_id: fx.viewerUser.id });
  });

  it('shows a refused transfer inside its dialog', async () => {
    mockApi({ 'PATCH /core/v1/libraries/:library_id': problem(500, 'internal_error') });
    render(<Libraries />);
    const detail = await manage('Films');
    await within(detail).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
    await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Transfer' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
  });

  it('deletes a library after the typed confirmation, which says source files stay', async () => {
    const m = mockApi({ 'DELETE /core/v1/libraries/:library_id': { status: 204 } });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    const dialog = screen.getByRole('alertdialog', { name: 'Delete Films?' });
    expect(within(dialog).getByText(/Source files are never deleted/)).toBeTruthy();
    const confirm = within(dialog).getByRole('button', { name: 'Delete library' }) as HTMLButtonElement;
    expect(confirm.disabled).toBe(true);
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'Films');
    await userEvent.click(confirm);
    await waitFor(() => expect(m.find('DELETE', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1));
    await waitFor(() => expect(screen.queryByRole('region', { name: 'Films' })).toBeNull());
  });

  it('shows a failed delete inside its dialog and stays signed in on a network failure', async () => {
    mockApi({
      'DELETE /core/v1/libraries/:library_id': () => {
        throw new TypeError('network down');
      },
    });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'Films');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Delete library' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
  });

  it('pages the folder picker past 200 directories and saves the folders', async () => {
    const dir = (n: number) => ({ name: `Dir ${n}`, path: `dir-${n}` });
    const m = mockApi({
      'GET /api/v1/admin/media-roots/films/directories': (c) =>
        c.query.get('cursor') === 'd2' ? { body: { items: [dir(201)], next_cursor: null } } : { body: { items: Array.from({ length: 200 }, (_, i) => dir(i + 1)), next_cursor: 'd2' } },
      'PATCH /api/v1/admin/libraries/:library_id': { body: fx.films },
    });
    render(<Libraries />);
    const detail = await manage('Films');
    const picker = await within(detail).findByRole('group', { name: 'Add a folder' });
    await within(picker).findByRole('option', { name: 'films' });
    await userEvent.selectOptions(within(picker).getByLabelText('Media root'), 'films');
    await within(picker).findByRole('button', { name: 'Dir 200' });
    expect(within(picker).queryByRole('button', { name: 'Dir 201' })).toBeNull();
    await userEvent.click(within(picker).getByRole('button', { name: 'Load more' }));
    await userEvent.click(await within(picker).findByRole('button', { name: 'Dir 201' }));
    const calls = m.find('GET', '/api/v1/admin/media-roots/films/directories');
    expect(calls.slice(0, 2).map((c) => [c.query.get('cursor'), c.query.get('limit')])).toEqual([
      [null, '200'],
      ['d2', '200'],
    ]);
    expect(calls.at(-1)!.query.get('path')).toBe('dir-201');
    await userEvent.click(within(picker).getByRole('button', { name: 'Add this folder' }));
    await userEvent.click(within(detail).getByRole('button', { name: 'Save folders' }));
    await waitFor(() => expect(m.find('PATCH', `/api/v1/admin/libraries/${fx.films.id}`)).toHaveLength(1));
    expect(m.find('PATCH', `/api/v1/admin/libraries/${fx.films.id}`)[0]!.body).toEqual({
      folders: [
        { root: 'films', path: '' },
        { root: 'films', path: 'dir-201' },
      ],
    });
  });

  it('lists a library’s shares and revokes one', async () => {
    let live = [fx.userShare, fx.everyoneShare];
    const m = mockApi({
      'GET /core/v1/shares': () => ({ body: { items: live, next_cursor: null } }),
      'DELETE /core/v1/shares/:share_id': (c) => {
        live = live.filter((s) => !c.path.endsWith(s.id));
        return { status: 204 };
      },
    });
    render(<Libraries />);
    const detail = await manage('Films');
    const table = await within(detail).findByRole('table', { name: 'Shares of Films' });
    expect(m.find('GET', '/core/v1/shares')[0]!.query.get('library_id')).toBe(fx.films.id);
    const user = (await within(table).findByText('Vic Viewer')).closest('tr')!;
    expect(within(user).getByText('The whole library')).toBeTruthy();
    expect(within(user).getByText('View')).toBeTruthy();
    expect(within(user).getByText('Never')).toBeTruthy();
    const everyone = within(table).getByText('Everyone').closest('tr')!;
    expect(within(everyone).getByText('title-42')).toBeTruthy();
    expect(within(everyone).getByText('View and download')).toBeTruthy();
    expect(within(everyone).getByText(/^in [67] d$/)).toBeTruthy();
    // Shares are made by the owner in the media pages, never here.
    expect(within(detail).queryByRole('button', { name: /^(share|add share|new share)/i })).toBeNull();
    await userEvent.click(within(user).getByRole('button', { name: 'Revoke' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Revoke share' }));
    await waitFor(() => expect(within(table).queryByText('Vic Viewer')).toBeNull());
    expect(m.find('DELETE', `/core/v1/shares/${fx.userShare.id}`)).toHaveLength(1);
    expect(m.find('POST', '/core/v1/shares')).toHaveLength(0);
  });

  it('passes axe with a library open and its shares listed', async () => {
    mockApi({ 'GET /core/v1/shares': { body: { items: [fx.userShare, fx.everyoneShare], next_cursor: null } } });
    window.history.replaceState(null, '', '/admin/libraries');
    render(<Console />);
    const detail = await manage('Films');
    await within(detail).findByText('Vic Viewer', { selector: 'td bdi' });
    await within(detail).findByRole('group', { name: 'Add a folder' });
    const r = await axe.run(document.body, {
      runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
      rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
    });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  });
});

describe('the users page', () => {
  it('has no library access panels and no download switch', async () => {
    const m = mockApi();
    window.history.replaceState(null, '', `/admin/users/${fx.viewerUser.id}`);
    render(<Console />);
    await screen.findByRole('heading', { level: 1, name: 'Vic Viewer' });
    await screen.findByRole('region', { name: 'Devices' });
    expect(screen.queryByRole('region', { name: 'Video libraries' })).toBeNull();
    expect(screen.queryByRole('region', { name: 'Music, audiobook and podcast libraries' })).toBeNull();
    expect(screen.queryByRole('checkbox', { name: /download/i })).toBeNull();
    expect(m.find('GET', '/api/v1/admin/libraries')).toHaveLength(0);
    expect(m.find('GET', '/v1/admin/scans')).toHaveLength(0);
  });
});
