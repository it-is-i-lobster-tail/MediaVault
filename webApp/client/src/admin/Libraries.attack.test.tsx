import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, getSession, type Core } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn, type Call } from '../test/mockApi';
import { Console } from './Console';
import { kindNames, Libraries } from './Libraries';

const problem = (status: number, code: string) => ({ status, body: { type: 'about:blank', title: code, status, code } });
const raw = (ms: number) => new Promise((r) => setTimeout(r, ms));
/** Waits inside act, so late state updates are flushed rather than logged. */
const sleep = (ms: number) => act(async () => void (await raw(ms)));
/** Slows every answer so a second click lands while the first request is in flight. */
const slow = (ms = 120) => {
  const inner = globalThis.fetch;
  globalThis.fetch = (async (...a: Parameters<typeof fetch>) => {
    await raw(ms);
    return inner(...a);
  }) as typeof fetch;
};
const lib = (n: number, over: Partial<Core['Library']> = {}): Core['Library'] => ({ ...fx.filmsLibrary, id: `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`, name: `Lib ${n}`, ...over });
const page = (items: unknown[], next: string | null = null) => ({ body: { items, next_cursor: next } });
const createForm = () => screen.getByRole('region', { name: 'Add a library' });
async function manage(name: string) {
  await userEvent.click(await screen.findByRole('button', { name: `Manage ${name}` }));
  return screen.getByRole('region', { name });
}
const axeRun = () =>
  axe.run(document.body, {
    runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
    rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
  });

let logged: unknown[][];
beforeEach(() => {
  configureSession('admin');
  signedIn();
  logged = [];
  for (const level of ['log', 'info', 'warn', 'error', 'debug'] as const) vi.spyOn(console, level).mockImplementation((...a: unknown[]) => void logged.push(a));
});
afterEach(async () => {
  // Loads still in flight (the owner search, shares, roots) settle inside act before the console is checked.
  await act(async () => void (await raw(60)));
  cleanup();
  vi.restoreAllMocks();
  expect(logged).toEqual([]);
});

describe('double clicks send one request', () => {
  it('create', async () => {
    const m = mockApi({ 'POST /core/v1/libraries': (c: Call) => ({ status: 201, body: { ...fx.filmsLibrary, name: (c.body as Core['LibraryCreate']).name } }) });
    slow();
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), 'Once');
    await userEvent.dblClick(within(form).getByRole('button', { name: 'Add library' }));
    await sleep(400);
    expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1);
  });

  it('rename', async () => {
    const m = mockApi({ 'PATCH /core/v1/libraries/:library_id': { body: { ...fx.filmsLibrary, name: 'Cinema' } } });
    render(<Libraries />);
    const detail = await manage('Films');
    slow();
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Cinema');
    await userEvent.dblClick(within(detail).getByRole('button', { name: 'Rename' }));
    await sleep(400);
    expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1);
  });

  it('transfer', async () => {
    const m = mockApi({ 'PATCH /core/v1/libraries/:library_id': { body: { ...fx.filmsLibrary, owner: fx.viewerRef } } });
    render(<Libraries />);
    const detail = await manage('Films');
    await within(detail).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
    await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
    slow();
    await userEvent.dblClick(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Transfer' }));
    await sleep(400);
    expect(m.find('PATCH', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1);
  });

  it('delete', async () => {
    const m = mockApi({ 'DELETE /core/v1/libraries/:library_id': { status: 204 } });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'Films');
    slow();
    await userEvent.dblClick(within(dialog).getByRole('button', { name: 'Delete library' }));
    await sleep(400);
    expect(m.find('DELETE', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1);
  });

  it('revoke', async () => {
    const m = mockApi({ 'GET /core/v1/shares': page([fx.userShare]), 'DELETE /core/v1/shares/:share_id': { status: 204 } });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(await within(detail).findByRole('button', { name: 'Revoke' }));
    slow();
    await userEvent.dblClick(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Revoke share' }));
    await sleep(400);
    expect(m.find('DELETE', `/core/v1/shares/${fx.userShare.id}`)).toHaveLength(1);
  });

  it('create by Enter pressed twice', async () => {
    const m = mockApi({ 'POST /core/v1/libraries': { status: 201, body: fx.filmsLibrary } });
    slow();
    render(<Libraries />);
    await userEvent.type(within(createForm()).getByLabelText('Name'), 'Once{Enter}{Enter}');
    await sleep(400);
    expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1);
  });
});

describe('name conflicts', () => {
  it('a 409 on create stays on the form, keeps the name and the session', async () => {
    mockApi({ 'POST /core/v1/libraries': problem(409, 'name_taken') });
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), 'Films');
    await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
    expect(await within(form).findByRole('alert')).toBeTruthy();
    expect((within(form).getByLabelText('Name') as HTMLInputElement).value).toBe('Films');
    expect(getSession().status).toBe('signed-in');
    // The form is usable again.
    expect((within(form).getByRole('button', { name: 'Add library' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('a 409 on rename shows beside the rename form and keeps the typed name', async () => {
    mockApi({ 'PATCH /core/v1/libraries/:library_id': problem(409, 'name_taken') });
    render(<Libraries />);
    const detail = await manage('Films');
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Records');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    expect(await within(detail).findByRole('alert')).toBeTruthy();
    expect((within(detail).getByLabelText('Name') as HTMLInputElement).value).toBe('Records');
    expect(getSession().status).toBe('signed-in');
  });

  it('a rename error is gone after a later success', async () => {
    let n = 0;
    mockApi({ 'PATCH /core/v1/libraries/:library_id': () => (n++ === 0 ? problem(409, 'name_taken') : { body: { ...fx.filmsLibrary, name: 'Cinema' } }) });
    render(<Libraries />);
    const detail = await manage('Films');
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Cinema');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    await within(detail).findByRole('alert');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    await waitFor(() => expect(within(screen.getByRole('region', { name: /Cinema|Films/ })).queryByRole('alert')).toBeNull());
  });
});

describe('hostile names', () => {
  const hostile: [string, string][] = [
    ['html', '<img src=x onerror=alert(1)><b>bold</b>'],
    ['rtl override', 'abc\u202Efdp.exe\u202C'],
    ['isolates', '\u2066x\u2069 \u2067y'],
    ['long unbroken', 'W'.repeat(100)],
    ['quotes', `"';--</title>`],
  ];
  for (const [label, name] of hostile) {
    it(`renders ${label} as text in the table, the detail, the dialogs and the accessible names`, async () => {
      mockApi({ 'GET /core/v1/libraries': page([lib(1, { name, owner: { id: fx.viewerUser.id, display_name: name } })]) });
      render(<Libraries />);
      const table = await screen.findByRole('table', { name: 'Libraries' });
      expect(document.querySelector('img')).toBeNull();
      expect(document.querySelector('b')).toBeNull();
      const cells = within(table).getAllByText(name, { selector: 'bdi' });
      expect(cells.length).toBe(2); // name and owner, each isolated
      const button = within(table).getByRole('button', { name: /^Manage / });
      expect(button.getAttribute('aria-label')).not.toMatch(/[\u202A-\u202E\u2066-\u2069]/);
      await userEvent.click(button);
      const region = screen.getAllByRole('region').find((r) => r.querySelector('dl.facts'))!;
      expect(within(region).getAllByText(name, { selector: 'bdi' }).length).toBeGreaterThan(0);
      expect(region.querySelector('img')).toBeNull();
      await userEvent.click(within(region).getByRole('button', { name: 'Delete library' }));
      const dialog = screen.getByRole('alertdialog');
      expect(within(dialog).getByRole('heading').textContent).not.toMatch(/[\u202A-\u202E\u2066-\u2069]/);
      const phrase = within(dialog).getByText(/to confirm/).querySelector('code')!.textContent!;
      const submit = within(dialog).getByRole('button', { name: 'Delete library' }) as HTMLButtonElement;
      expect(submit.disabled).toBe(true);
      await userEvent.type(within(dialog).getByLabelText(/to confirm/), phrase.replace(/[{[]/g, '$&$&'));
      expect(submit.disabled).toBe(false);
      const r = await axeRun();
      expect(r.violations.map((v) => v.id)).toEqual([]);
    });
  }

// DEFECT: Confirm unlocks at once when plain(phrase) is empty (ui.tsx:227). it.fails flips to a failure once fixed.
  it('a name made only of bidi controls does not unlock delete without typing', async () => {
    const name = '\u202E\u202C';
    mockApi({ 'GET /core/v1/libraries': page([lib(1, { name })]) });
    render(<Libraries />);
    const button = await screen.findByRole('button', { name: /^Manage/ });
    await userEvent.click(button);
    await userEvent.click(screen.getByRole('button', { name: 'Delete library' }));
    const submit = within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Delete library' }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);
  });

  it('an empty name from the server does not break the page', async () => {
    mockApi({ 'GET /core/v1/libraries': page([lib(1, { name: '' })]) });
    render(<Libraries />);
    await userEvent.click(await screen.findByRole('button', { name: /^Manage/ }));
    expect(screen.getByRole('button', { name: 'Rename' })).toBeTruthy();
  });

  it('creating with blank or padded names', async () => {
    const m = mockApi({ 'POST /core/v1/libraries': { status: 201, body: fx.filmsLibrary } });
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), '   ');
    expect((within(form).getByRole('button', { name: 'Add library' }) as HTMLButtonElement).disabled).toBe(true);
    await userEvent.type(within(form).getByLabelText('Name'), '{Enter}');
    expect(m.find('POST', '/core/v1/libraries')).toHaveLength(0);
  });

  it('a 100-character name is sent whole; the input caps at 100', async () => {
    const m = mockApi({ 'POST /core/v1/libraries': { status: 201, body: fx.filmsLibrary } });
    render(<Libraries />);
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name'), 'x'.repeat(120));
    await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
    await waitFor(() => expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1));
    expect((m.find('POST', '/core/v1/libraries')[0]!.body as { name: string }).name).toHaveLength(100);
  });
});

describe('the typed delete confirmation', () => {
  for (const typed of ['Film', 'Films ', ' Films', 'films', 'FILMS', 'Films!', 'Fi lms', 'Films\u200B']) {
    it(`stays locked for ${JSON.stringify(typed)}`, async () => {
      const m = mockApi({ 'DELETE /core/v1/libraries/:library_id': { status: 204 } });
      render(<Libraries />);
      const detail = await manage('Films');
      await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
      const dialog = screen.getByRole('alertdialog');
      await userEvent.type(within(dialog).getByLabelText(/to confirm/), typed);
      const submit = within(dialog).getByRole('button', { name: 'Delete library' }) as HTMLButtonElement;
      expect(submit.disabled).toBe(true);
      await userEvent.type(within(dialog).getByLabelText(/to confirm/), '{Enter}');
      expect(m.find('DELETE', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(0);
    });
  }

  it('Enter in the field with the exact name deletes once; cancel and Escape send nothing', async () => {
    const m = mockApi({ 'DELETE /core/v1/libraries/:library_id': { status: 204 } });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(m.find('DELETE', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(0);
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    await userEvent.type(within(screen.getByRole('alertdialog')).getByLabelText(/to confirm/), 'Films{Enter}');
    await waitFor(() => expect(m.find('DELETE', `/core/v1/libraries/${fx.films.id}`)).toHaveLength(1));
  });

  it('a delete that answers 404 shows inside the dialog and leaves it closable', async () => {
    mockApi({ 'DELETE /core/v1/libraries/:library_id': problem(404, 'not_found') });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.type(within(dialog).getByLabelText(/to confirm/), 'Films');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Delete library' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });
});

describe('transfer', () => {
  it('to yourself, from another owner, sends your id', async () => {
    const m = mockApi({ 'PATCH /core/v1/libraries/:library_id': { body: { ...recordsAdmin() } } });
    render(<Libraries />);
    const detail = await manage('Records');
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), `You (Avery Admin)`);
    await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Transfer' }));
    await waitFor(() => expect(m.find('PATCH', `/core/v1/libraries/${fx.recordsLibrary.id}`)).toHaveLength(1));
    expect(m.find('PATCH', `/core/v1/libraries/${fx.recordsLibrary.id}`)[0]!.body).toEqual({ owner_id: fx.adminUser.id });
  });

  it('to the current owner is not offered', async () => {
    mockApi();
    render(<Libraries />);
    const detail = await manage('Films');
    expect((within(detail).getByRole('button', { name: 'Transfer' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('a search that finds nobody leaves only you and the owner, and no error', async () => {
    mockApi({ 'GET /core/v1/share-recipients': page([]) });
    render(<Libraries />);
    const detail = await manage('Records');
    await userEvent.type(within(detail).getByLabelText('Find a user by name'), 'zzzz');
    await waitFor(() => expect(within(detail).getByLabelText('New owner')).toBeTruthy());
    await sleep(100);
    const opts = within(within(detail).getByLabelText('New owner')).getAllByRole('option').map((o) => o.textContent);
    expect(opts).toEqual(['You (Avery Admin)', 'Vic Viewer']);
    expect(within(detail).queryByRole('alert')).toBeNull();
  });

  it('a failing user search shows an error and keeps the session', async () => {
    mockApi({ 'GET /core/v1/share-recipients': problem(503, 'unavailable') });
    render(<Libraries />);
    const detail = await manage('Films');
    expect(await within(detail).findAllByRole('alert')).not.toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
  });

  it('cancelling the dialog sends nothing', async () => {
    const m = mockApi();
    render(<Libraries />);
    const detail = await manage('Films');
    await within(detail).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
    await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Cancel' }));
    expect(m.calls.filter((c) => c.method === 'PATCH')).toHaveLength(0);
  });

  it('owner_has_libraries / not_owner from the server show in the dialog', async () => {
    mockApi({ 'PATCH /core/v1/libraries/:library_id': problem(403, 'not_owner') });
    render(<Libraries />);
    const detail = await manage('Films');
    await within(detail).findByRole('option', { name: 'Vic Viewer' });
    await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
    await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Transfer' }));
    expect((await within(dialog).findByRole('alert')).textContent).toContain('Only the owner of the library may do this.');
    expect(within(detail).queryByRole('alert')).toBeNull();
  });
});
const recordsAdmin = () => ({ ...fx.recordsLibrary, owner: fx.adminRef });

describe('list sizes', () => {
  it('0 libraries', async () => {
    mockApi({ 'GET /core/v1/libraries': page([]) });
    render(<Libraries />);
    expect(await screen.findByText('No libraries yet.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: /^Manage/ })).toBeNull();
    expect(createForm()).toBeTruthy();
  });

  it('201 libraries in two pages: every one listed once, 200 per request', async () => {
    const all = Array.from({ length: 201 }, (_, i) => lib(i + 1));
    const m = mockApi({ 'GET /core/v1/libraries': (c) => (c.query.get('cursor') === 'p2' ? page(all.slice(200)) : page(all.slice(0, 200), 'p2')) });
    render(<Libraries />);
    const table = await screen.findByRole('table', { name: 'Libraries' });
    expect(within(table).getAllByRole('row')).toHaveLength(201);
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(202));
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.find('GET', '/core/v1/libraries').map((c) => c.query.get('limit'))).toEqual(['200', '200']);
  });

// DEFECT: the detail keeps the `created` copy (Libraries.tsx selected), so a rename or transfer is not shown.
  it('a library created beyond the loaded pages opens, and shows its new name after a rename', async () => {
    const all = Array.from({ length: 201 }, (_, i) => lib(i + 1));
    const fresh = lib(999, { name: 'Zzz fresh' });
    let renamed = '';
    mockApi({
      'GET /core/v1/libraries': (c) => (c.query.get('cursor') === 'p2' ? page([...all.slice(200), fresh]) : page(all.slice(0, 200), 'p2')),
      'POST /core/v1/libraries': { status: 201, body: fresh },
      'PATCH /core/v1/libraries/:library_id': (c) => {
        renamed = (c.body as { name: string }).name;
        return { body: { ...fresh, name: renamed, updated_at: fresh.updated_at + 1 } };
      },
    });
    render(<Libraries />);
    await screen.findByRole('table', { name: 'Libraries' });
    await userEvent.type(within(createForm()).getByLabelText('Name'), 'Zzz fresh');
    await userEvent.click(within(createForm()).getByRole('button', { name: 'Add library' }));
    const detail = await screen.findByRole('region', { name: 'Zzz fresh' });
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Renamed');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    await waitFor(() => expect(renamed).toBe('Renamed'));
    await sleep(100);
    expect(screen.queryByRole('region', { name: 'Zzz fresh' })).toBeNull();
  });

  it('a failing second page keeps the first and can retry', async () => {
    let fail = true;
    mockApi({ 'GET /core/v1/libraries': (c) => (c.query.get('cursor') === 'p2' ? (fail ? problem(503, 'unavailable') : page([lib(2)])) : page([lib(1)], 'p2')) });
    render(<Libraries />);
    await screen.findByText('Lib 1', { selector: 'bdi' });
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findAllByRole('alert')).not.toHaveLength(0);
    expect(screen.getByText('Lib 1', { selector: 'bdi' })).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
    fail = false;
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByText('Lib 2', { selector: 'bdi' })).toBeTruthy();
  });
});

describe('revoking shares', () => {
// DEFECT: a failed revoke never reloads the list, so the vanished share stays listed (Libraries.tsx Shares).
  it('a share that is already gone (404) shows an error in the dialog and the row can be refreshed away', async () => {
    let live = [fx.userShare];
    const m = mockApi({ 'GET /core/v1/shares': () => page(live), 'DELETE /core/v1/shares/:share_id': () => { live = []; return problem(404, 'not_found'); } });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(await within(detail).findByRole('button', { name: 'Revoke' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke share' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    // The share is gone on the server: the list must not keep offering it.
    await waitFor(() => expect(m.find('GET', '/core/v1/shares').length).toBeGreaterThan(1));
  });

  for (const [status, code] of [[500, 'internal_error'], [503, 'unavailable'], [429, 'request_limit']] as const) {
    it(`a ${status} on revoke stays signed in and inside the dialog`, async () => {
      mockApi({ 'GET /core/v1/shares': page([fx.userShare]), 'DELETE /core/v1/shares/:share_id': problem(status, code) });
      render(<Libraries />);
      const detail = await manage('Films');
      await userEvent.click(await within(detail).findByRole('button', { name: 'Revoke' }));
      const dialog = screen.getByRole('alertdialog');
      await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke share' }));
      expect(await within(dialog).findByRole('alert')).toBeTruthy();
      expect(within(detail).queryByRole('alert')).toBeNull();
      expect(getSession().status).toBe('signed-in');
    });
  }

  it('a network failure on revoke stays signed in', async () => {
    mockApi({
      'GET /core/v1/shares': page([fx.userShare]),
      'DELETE /core/v1/shares/:share_id': () => {
        throw new TypeError('down');
      },
    });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(await within(detail).findByRole('button', { name: 'Revoke' }));
    const dialog = screen.getByRole('alertdialog');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Revoke share' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    expect(getSession().status).toBe('signed-in');
  });

  it('an admin who does not own the library can revoke its shares, and no share can be created', async () => {
    const m = mockApi({ 'GET /core/v1/shares': page([{ ...fx.userShare, library_id: fx.recordsLibrary.id }]), 'DELETE /core/v1/shares/:share_id': { status: 204 } });
    render(<Libraries />);
    const detail = await manage('Records');
    expect(await within(detail).findByRole('button', { name: 'Revoke' })).toBeTruthy();
    expect(within(detail).queryByRole('button', { name: /share/i })).toBeNull();
    expect(screen.queryByRole('button', { name: /^(add|new|create) share/i })).toBeNull();
    expect(m.calls.filter((c) => c.method === 'POST' && c.path.includes('/shares'))).toHaveLength(0);
  });

  it('a grantee whose name cannot be read is shown as unknown, an expired share is flagged', async () => {
    mockApi({ 'GET /core/v1/shares': page([{ ...fx.userShare, expires_at: 1000 }]), 'GET /api/v1/admin/users/:user_id': problem(404, 'not_found') });
    render(<Libraries />);
    const detail = await manage('Films');
    expect(await within(detail).findByText('an unknown user')).toBeTruthy();
    expect(within(detail).getByText('expired')).toBeTruthy();
  });

  it('shares list pages past 200 with Load more', async () => {
    const shares = (from: number, n: number) => Array.from({ length: n }, (_, i) => ({ ...fx.userShare, id: `aaaaaaaa-aaaa-4aaa-8aaa-${String(from + i).padStart(12, '0')}` }));
    const m = mockApi({ 'GET /core/v1/shares': (c) => (c.query.get('cursor') === 's2' ? page(shares(200, 1)) : page(shares(0, 200), 's2')) });
    render(<Libraries />);
    const detail = await manage('Films');
    const table = await within(detail).findByRole('table', { name: 'Shares of Films' });
    expect(within(table).getAllByRole('row')).toHaveLength(201);
    await userEvent.click(within(detail).getByRole('button', { name: 'Load more' }));
    await waitFor(() => expect(within(table).getAllByRole('row')).toHaveLength(202));
    expect(m.find('GET', '/core/v1/shares').every((c) => c.query.get('limit') === '200')).toBe(true);
  });
});

describe('access and failures of the list', () => {
  it('a non-admin gets the admins-only page and the libraries are never requested', async () => {
    const m = mockApi({ 'GET /core/v1/me': { body: fx.viewerUser } });
    signedIn(fx.viewerUser);
    window.history.replaceState(null, '', '/admin/libraries');
    render(<Console />);
    expect(await screen.findByRole('heading', { level: 1, name: 'Admins only' })).toBeTruthy();
    expect(m.find('GET', '/core/v1/libraries')).toHaveLength(0);
  });

  it('a 403 from the list shows an error and keeps the session', async () => {
    mockApi({ 'GET /core/v1/libraries': problem(403, 'forbidden') });
    render(<Libraries />);
    expect(await screen.findAllByRole('alert')).not.toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
  });

  for (const [status, code] of [[500, 'internal_error'], [503, 'unavailable'], [429, 'request_limit']] as const) {
    it(`a ${status} on the list keeps the session and offers a retry that recovers`, async () => {
      let fail = true;
      mockApi({ 'GET /core/v1/libraries': () => (fail ? problem(status, code) : page([fx.filmsLibrary])) });
      render(<Libraries />);
      const retry = await screen.findByRole('button', { name: 'Retry' });
      expect(getSession().status).toBe('signed-in');
      fail = false;
      await userEvent.click(retry);
      expect(await screen.findByText('Films', { selector: 'td bdi' })).toBeTruthy();
    });
  }

  it('a network failure on the list keeps the session', async () => {
    mockApi({
      'GET /core/v1/libraries': () => {
        throw new TypeError('Failed to fetch');
      },
    });
    render(<Libraries />);
    expect(await screen.findAllByRole('alert')).not.toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
  });
});

describe('every kind’s create body', () => {
  for (const kind of Object.keys(kindNames) as Core['LibraryKind'][]) {
    it(`${kind}: vault, no native_folder, and an owner_id only for someone else`, async () => {
      const m = mockApi({ 'POST /core/v1/libraries': { status: 201, body: fx.filmsLibrary }, 'GET /core/v1/share-recipients': page([fx.viewerRef]) });
      render(<Libraries />);
      const form = createForm();
      await userEvent.selectOptions(within(form).getByLabelText('Kind'), kind);
      await userEvent.type(within(form).getByLabelText('Name'), 'A');
      await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
      await waitFor(() => expect(m.find('POST', '/core/v1/libraries')).toHaveLength(1));
      expect(m.find('POST', '/core/v1/libraries')[0]!.body).toStrictEqual({ name: 'A', kind, source_mode: 'vault' });
    });
  }

  it('the kind list is exactly the six kinds and the form never offers native', async () => {
    mockApi();
    render(<Libraries />);
    await within(createForm()).findByRole('option', { name: 'Vic Viewer' });
    const opts = within(within(createForm()).getByLabelText('Kind')).getAllByRole('option').map((o) => (o as HTMLOptionElement).value);
    expect(opts).toEqual(['movies', 'shows', 'youtube', 'music', 'audiobooks', 'podcasts']);
    expect(createForm().textContent).not.toMatch(/native/i);
  });
});

describe('video folders', () => {
  it('Save is off with no folder (minItems 1) and sends nothing', async () => {
    const m = mockApi({ 'GET /api/v1/admin/libraries/:library_id': { body: { ...fx.films, folders: [] } } });
    render(<Libraries />);
    const detail = await manage('Films');
    const save = await within(detail).findByRole('button', { name: 'Save folders' });
    expect((save as HTMLButtonElement).disabled).toBe(true);
    await userEvent.click(save);
    expect(m.calls.filter((c) => c.method === 'PATCH')).toHaveLength(0);
  });

  it('removing the last folder turns Save off', async () => {
    const m = mockApi();
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(await within(detail).findByRole('button', { name: 'Remove' }));
    expect((within(detail).getByRole('button', { name: 'Save folders' }) as HTMLButtonElement).disabled).toBe(true);
    expect(m.calls.filter((c) => c.method === 'PATCH')).toHaveLength(0);
  });

  it('choosing a root then going back to Choose… offers no add and adds nothing', async () => {
    mockApi();
    render(<Libraries />);
    const detail = await manage('Films');
    const picker = await within(detail).findByRole('group', { name: 'Add a folder' });
    await within(picker).findByRole('option', { name: 'films' });
    await userEvent.selectOptions(within(picker).getByLabelText('Media root'), 'films');
    expect(within(picker).getByRole('button', { name: 'Add this folder' })).toBeTruthy();
    await userEvent.selectOptions(within(picker).getByLabelText('Media root'), '');
    expect(within(picker).queryByRole('button', { name: 'Add this folder' })).toBeNull();
    expect(within(detail).getAllByRole('listitem').filter((li) => li.textContent?.includes('Remove'))).toHaveLength(1);
  });

  it('adding the same folder twice keeps one; Up walks back to the root', async () => {
    const m = mockApi({
      'GET /api/v1/admin/media-roots/films/directories': (c) => (c.query.get('path') === 'a' ? page([{ name: 'b', path: 'a/b' }]) : c.query.get('path') === 'a/b' ? page([]) : page([{ name: 'a', path: 'a' }])),
      'PATCH /api/v1/admin/libraries/:library_id': { body: fx.films },
    });
    render(<Libraries />);
    const detail = await manage('Films');
    const picker = await within(detail).findByRole('group', { name: 'Add a folder' });
    await within(picker).findByRole('option', { name: 'films' });
    await userEvent.selectOptions(within(picker).getByLabelText('Media root'), 'films');
    await userEvent.click(await within(picker).findByRole('button', { name: 'a' }));
    await userEvent.click(await within(picker).findByRole('button', { name: 'b' }));
    await userEvent.click(within(picker).getByRole('button', { name: 'Add this folder' }));
    await userEvent.click(within(picker).getByRole('button', { name: 'Add this folder' }));
    await userEvent.click(within(picker).getByRole('button', { name: 'Up' }));
    await userEvent.click(within(picker).getByRole('button', { name: 'Up' }));
    expect(within(picker).queryByRole('button', { name: 'Up' })).toBeNull();
    await userEvent.click(within(detail).getByRole('button', { name: 'Save folders' }));
    await waitFor(() => expect(m.find('PATCH', `/api/v1/admin/libraries/${fx.films.id}`)).toHaveLength(1));
    expect(m.find('PATCH', `/api/v1/admin/libraries/${fx.films.id}`)[0]!.body).toEqual({
      folders: [
        { root: 'films', path: '' },
        { root: 'films', path: 'a/b' },
      ],
    });
  });

  it('a refused folder save shows its error and stays signed in; saved flag clears on edit', async () => {
    mockApi({ 'PATCH /api/v1/admin/libraries/:library_id': problem(409, 'folder_already_bound') });
    render(<Libraries />);
    const detail = await manage('Films');
    await userEvent.click(await within(detail).findByRole('button', { name: 'Save folders' }));
    expect(await within(detail).findByRole('alert')).toBeTruthy();
    expect(within(detail).queryByRole('status')).toBeNull();
    expect(getSession().status).toBe('signed-in');
  });

  it('double-clicking Save folders sends one PATCH', async () => {
    const m = mockApi({ 'PATCH /api/v1/admin/libraries/:library_id': { body: fx.films } });
    render(<Libraries />);
    const detail = await manage('Films');
    const save = await within(detail).findByRole('button', { name: 'Save folders' });
    slow();
    await userEvent.dblClick(save);
    await sleep(400);
    expect(m.find('PATCH', `/api/v1/admin/libraries/${fx.films.id}`)).toHaveLength(1);
  });

  it('media roots that fail to load show an error, not a sign-out', async () => {
    mockApi({ 'GET /api/v1/admin/media-roots': problem(503, 'unavailable') });
    render(<Libraries />);
    const detail = await manage('Films');
    expect(await within(detail).findAllByRole('alert')).not.toHaveLength(0);
    expect(getSession().status).toBe('signed-in');
  });

  it('a hostile directory name is isolated and does not become markup', async () => {
    mockApi({ 'GET /api/v1/admin/media-roots/films/directories': page([{ name: '<u>x</u>\u202Efdp', path: 'x' }]) });
    render(<Libraries />);
    const detail = await manage('Films');
    const picker = await within(detail).findByRole('group', { name: 'Add a folder' });
    await within(picker).findByRole('option', { name: 'films' });
    await userEvent.selectOptions(within(picker).getByLabelText('Media root'), 'films');
    await within(picker).findByText('<u>x</u>\u202Efdp', { selector: 'bdi' });
    expect(picker.querySelector('u')).toBeNull();
  });
});

describe('the scans', () => {
  it('a running scan on the Dashboard links to its report under the Libraries path', async () => {
    const running = { id: 'scan-77', library_id: fx.films.id, state: 'running', trigger: 'manual', files_seen: 1, files_added: 0, files_changed: 0, files_removed: 0, items_added: 0, items_removed: 0, created_at: fx.films.created_at, started_at: fx.films.created_at };
    mockApi({
      'GET /api/v1/admin/status': { body: { ...fx.videoStatus, running_scans: [running] } },
      'GET /api/v1/admin/scans/:scan_id': { body: running },
      'GET /api/v1/admin/scans/:scan_id/entries': page([]),
    });
    window.history.replaceState(null, '', '/admin');
    render(<Console />);
    const link = await screen.findByRole('link', { name: 'Report' });
    expect(link.getAttribute('href')).toBe('/admin/libraries/scans/scan-77');
    await userEvent.click(link);
    expect(window.location.pathname).toBe('/admin/libraries/scans/scan-77');
    expect(await screen.findByRole('heading', { level: 1, name: /scan/i })).toBeTruthy();
    expect(screen.queryByText(/not found|Nothing here/i)).toBeNull();
  });

  it('the old /admin/video paths are gone', async () => {
    mockApi();
    window.history.replaceState(null, '', '/admin/video/scans/x');
    render(<Console />);
    expect(await screen.findByRole('heading', { level: 1 })).toBeTruthy();
    expect(screen.queryByRole('heading', { level: 1, name: 'Libraries' })).toBeNull();
  });

  it('the nav has one Libraries link and no Video or Music links', async () => {
    mockApi();
    window.history.replaceState(null, '', '/admin/libraries');
    render(<Console />);
    const nav = await screen.findByRole('navigation', { name: 'Sections' });
    expect(within(nav).getAllByRole('link').map((a) => a.textContent)).toContain('Libraries');
    expect(within(nav).queryByRole('link', { name: /video libraries|music and audiobooks/i })).toBeNull();
    expect(within(nav).getByRole('link', { name: 'Libraries' }).getAttribute('aria-current')).toBe('page');
  });
});

describe('axe', () => {
  it('empty list', async () => {
    mockApi({ 'GET /core/v1/libraries': page([]) });
    render(<Libraries />);
    await screen.findByText('No libraries yet.');
    expect((await axeRun()).violations.map((v) => v.id)).toEqual([]);
  });

  for (const which of ['transfer', 'delete', 'revoke'] as const) {
    it(`with the ${which} dialog open`, async () => {
      mockApi({ 'GET /core/v1/shares': page([fx.userShare]) });
      render(<Libraries />);
      const detail = await manage('Films');
      await within(detail).findByRole('group', { name: 'Add a folder' });
      if (which === 'transfer') {
        await within(detail).findByRole('option', { name: 'Vic Viewer' });
        await userEvent.selectOptions(within(detail).getByLabelText('New owner'), 'Vic Viewer');
        await userEvent.click(within(detail).getByRole('button', { name: 'Transfer' }));
      } else if (which === 'delete') await userEvent.click(within(detail).getByRole('button', { name: 'Delete library' }));
      else await userEvent.click(await within(detail).findByRole('button', { name: 'Revoke' }));
      expect(screen.getByRole('alertdialog')).toBeTruthy();
      expect((await axeRun()).violations.map((v) => v.id)).toEqual([]);
    });
  }

  it('with errors showing in the create form and the rename form', async () => {
    mockApi({ 'POST /core/v1/libraries': problem(409, 'name_taken'), 'PATCH /core/v1/libraries/:library_id': problem(409, 'name_taken') });
    render(<Libraries />);
    const detail = await manage('Films');
    const form = createForm();
    await userEvent.type(within(form).getByLabelText('Name', { selector: 'input' }), 'X');
    await userEvent.click(within(form).getByRole('button', { name: 'Add library' }));
    await within(form).findByRole('alert');
    const name = within(detail).getByLabelText('Name');
    await userEvent.clear(name);
    await userEvent.type(name, 'Y');
    await userEvent.click(within(detail).getByRole('button', { name: 'Rename' }));
    await within(detail).findByRole('alert');
    expect((await axeRun()).violations.map((v) => v.id)).toEqual([]);
  });
});
