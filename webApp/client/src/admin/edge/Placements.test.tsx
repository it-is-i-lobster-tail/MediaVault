import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Placements } from './Placements';
import { usePolicy } from './policy';

const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const placed = fx.edgePolicy.placements[0]!;
const tunes: Core['Library'] = { ...fx.placedLibrary, id: '99999999-9999-4999-8999-999999999999', name: 'Tunes', kind: 'music' };
const libraries = (items: Core['Library'][], next_cursor: string | null = null) => ({ 'GET /core/v1/libraries': { body: { items, next_cursor } } });
/** A server that stores what it is sent under the next revision. */
const stores = { [`PUT ${route}`]: (c: { body: unknown }) => ({ body: { ...(c.body as Core['EdgePolicy']), revision: (c.body as Core['EdgePolicy']).revision + 1 } }) };
const sent = (m: ReturnType<typeof mockApi>, i = 0) => m.find('PUT', route)[i]!.body as Core['EdgePolicy'];

function Shown({ edge }: { edge: Core['Edge'] }) {
  return <Placements edge={edge} policy={usePolicy(edge.id)} onSaved={() => {}} />;
}

async function show(edge: Core['Edge'] = fx.edge) {
  render(<Shown edge={edge} />);
  await screen.findByRole('table', { name: 'Placements on the edge' });
}

async function openAdd() {
  await userEvent.click(screen.getByRole('button', { name: 'Add placement' }));
  return screen.getByRole('alertdialog');
}

async function add(dialog: HTMLElement, library: string, tier = 'cold', objects = 'originals') {
  await userEvent.selectOptions(within(dialog).getByLabelText('Library'), within(dialog).getByRole('option', { name: new RegExp(`^${library} `) }));
  await userEvent.selectOptions(within(dialog).getByLabelText('Tier'), tier);
  await userEvent.selectOptions(within(dialog).getByLabelText('Objects'), objects);
  await userEvent.click(within(dialog).getByRole('button', { name: 'Add' }));
}

const rowOf = (name: string) => screen.getByRole('rowheader', { name: new RegExp(name) }).closest('tr')!;

describe('the edge placements panel', () => {
  let logged: ReturnType<typeof vi.spyOn>[] = [];
  beforeEach(() => {
    configureSession('admin');
    signedIn();
    logged = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k));
  });
  afterEach(() => {
    // Unmount first: a failed console check must not leave this tree mounted for the next test.
    cleanup();
    // Library names, ids and URLs never reach the console; nothing else should either.
    expect(logged.flatMap((s) => s.mock.calls)).toEqual([]);
    logged.forEach((s) => s.mockRestore());
  });

  it('asks for every library, as an admin, and pages with the shared list', async () => {
    const m = mockApi({ 'GET /core/v1/libraries': (c) => ({ body: c.query.get('cursor') ? { items: [tunes], next_cursor: null } : { items: [fx.placedLibrary], next_cursor: 'p2' } }) });
    await show();
    const dialog = await openAdd();
    expect(within(dialog).queryByRole('option', { name: /^Tunes / })).toBeNull();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Load more' }));
    expect(await within(dialog).findByRole('option', { name: 'Tunes (music, music, owner Avery Admin)' })).toBeTruthy();
    const asked = m.find('GET', '/core/v1/libraries');
    expect(asked.map((c) => [c.query.get('all'), c.query.get('cursor')])).toEqual([
      ['true', null],
      ['true', 'p2'],
    ]);
  });

  it('adds a library placement: the loaded policy with one more placement, under If-Match', async () => {
    const m = mockApi({ ...libraries([fx.placedLibrary, tunes]), ...stores });
    await show();
    const dialog = await openAdd();
    await userEvent.selectOptions(within(dialog).getByLabelText('Library'), tunes.id);
    // The service comes from the library's kind.
    expect(within(dialog).getByText(/Service: music\./).textContent).toContain('holds nothing: music is not served');
    await add(dialog, 'Tunes', 'hot', 'all');
    expect(await screen.findByRole('rowheader', { name: 'Tunes' })).toBeTruthy();
    expect(screen.queryByRole('alertdialog')).toBeNull();
    const put = m.find('PUT', route)[0]!;
    expect(put.headers.get('If-Match')).toBe('"4"');
    const p = sent(m);
    const { placements, ...rest } = p;
    const { placements: was, ...loaded } = fx.edgePolicy;
    expect(rest).toEqual(loaded);
    expect(placements.slice(0, 1)).toEqual(was);
    expect(placements[1]).toEqual({ id: expect.stringMatching(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/), service: 'music', scope: 'library', ref_id: tunes.id, tier: 'hot', objects: 'all' });
  });

  it('removes a row: the list without it, everything else as loaded', async () => {
    const m = mockApi(stores);
    await show();
    await userEvent.click(screen.getByRole('button', { name: 'Remove Home films (video, cold, all)' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    expect(await screen.findByText(/Nothing placed/)).toBeTruthy();
    expect(m.find('PUT', route)[0]!.headers.get('If-Match')).toBe('"4"');
    expect(sent(m)).toEqual({ ...fx.edgePolicy, placements: [] });
  });

  it("shows the edge's desired, held and failed per row with the bytes desired and held, highlights failures, and says when nothing is reported", async () => {
    const second: Core['EdgePlacement'] = { id: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', service: 'video', scope: 'library', ref_id: fx.placedLibrary.id, tier: 'hot', objects: 'originals' };
    mockApi({ [`GET ${route}`]: { body: { ...fx.edgePolicy, placements: [placed, second] } } });
    const status = { ...fx.edge.status!, placements: [{ id: placed.id, desired: 1200, held: 1100, failed: 3, desired_bytes: 5 * 1024 ** 3, held_bytes: 4.5 * 1024 ** 3 }] };
    await show({ ...fx.edge, status });
    const [failing, unreported] = screen.getAllByRole('rowheader', { name: 'Home films' }).map((h) => h.closest('tr')!);
    const cells = within(failing!).getAllByRole('cell').map((c) => c.textContent);
    expect(cells.slice(0, 6)).toEqual(['video', 'cold', 'all', '1,200 5.0 GiB', '1,100 4.5 GiB', '3 failing']);
    expect(failing!.className).toBe('row-failed');
    expect(within(unreported!).getByText('not reported yet')).toBeTruthy();
    expect(unreported!.className).toBe('');
  });

  it('says not reported yet before any report', async () => {
    mockApi();
    await show({ ...fx.edge, status: undefined });
    expect(within(rowOf('Home films')).getByText('not reported yet')).toBeTruthy();
  });

  it('names a library the list does not have as unknown, and one past the pages read as not read yet', async () => {
    mockApi(libraries([tunes]));
    await show();
    expect(screen.getByRole('rowheader', { name: 'unknown library' })).toBeTruthy();
  });

  it('says not read yet while more library pages remain', async () => {
    mockApi(libraries([tunes], 'p2'));
    await show();
    expect(screen.getByRole('rowheader', { name: 'a library not on the pages read yet' })).toBeTruthy();
  });

  it('keeps a placement of a service that is not served and says it holds nothing', async () => {
    const music: Core['EdgePlacement'] = { ...placed, id: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', service: 'music', ref_id: tunes.id };
    mockApi({ ...libraries([fx.placedLibrary, tunes]), [`GET ${route}`]: { body: { ...fx.edgePolicy, placements: [placed, music] } } });
    await show();
    expect(within(rowOf('Tunes')).getByText('holds nothing: music is not served')).toBeTruthy();
    expect(within(rowOf('Home films')).queryByText(/holds nothing/)).toBeNull();
  });

  it('refuses a second placement of the same library and tier, and sends nothing', async () => {
    const m = mockApi(stores);
    await show();
    const dialog = await openAdd();
    await add(dialog, 'Home films', 'cold');
    const tier = within(dialog).getByLabelText('Tier');
    expect(tier.getAttribute('aria-invalid')).toBe('true');
    expect(document.getElementById(tier.getAttribute('aria-describedby')!)!.textContent).toBe('Home films is already placed in the cold tier.');
    expect(m.find('PUT', route)).toHaveLength(0);
    // The other tier is a different placement.
    await userEvent.selectOptions(tier, 'hot');
    // The refusal named the old choice; it goes with it.
    expect(tier.getAttribute('aria-invalid')).toBeNull();
    expect(within(dialog).queryByText(/already placed/)).toBeNull();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add' }));
    await screen.findByText('hot');
    expect(sent(m).placements).toHaveLength(2);
  });

  it('refuses a placement past 1000 before sending', async () => {
    const full = Array.from({ length: 1000 }, (_, i) => ({ ...placed, id: `77777777-7777-4777-8777-${String(i).padStart(12, '0')}` }));
    const m = mockApi({ ...libraries([fx.placedLibrary, tunes]), [`GET ${route}`]: { body: { ...fx.edgePolicy, placements: full } } });
    await show();
    const dialog = await openAdd();
    await add(dialog, 'Tunes');
    expect(within(dialog).getByRole('alert').textContent).toBe('The policy holds at most 1000 placements; remove one first.');
    expect(m.find('PUT', route)).toHaveLength(0);
  });

  it('on 412 reloads, shows what changed in the dialog and keeps the choice for the next try', async () => {
    const theirs: Core['EdgePlacement'] = { ...placed, id: 'cccccccc-cccc-4ccc-8ccc-cccccccccccc', tier: 'hot' };
    let current: Core['EdgePolicy'] = fx.edgePolicy;
    const m = mockApi({
      ...libraries([fx.placedLibrary, tunes]),
      [`GET ${route}`]: () => ({ body: current }),
      [`PUT ${route}`]: (c) => (c.headers.get('If-Match') !== `"${current.revision}"` ? { status: 412, body: { code: 'revision_mismatch', status: 412 } } : { body: { ...(c.body as Core['EdgePolicy']), revision: current.revision + 1 } }),
    });
    await show();
    // Another admin saves meanwhile.
    current = { ...fx.edgePolicy, revision: 7, purge_seq: 4, placements: [placed, theirs] };
    const dialog = await openAdd();
    await add(dialog, 'Tunes', 'cold', 'all');
    const alert = await within(dialog).findByText(/changed since you loaded it \(now revision 7\)/);
    const box = alert.closest('[role="alert"]')!;
    expect(box.textContent).toContain('placement added: Home films (video, hot, all)');
    expect(box.textContent).toContain('purge_seq: 3 → 4');
    // The choice survives the reload.
    expect((within(dialog).getByLabelText('Library') as HTMLSelectElement).value).toBe(tunes.id);
    expect((within(dialog).getByLabelText('Objects') as HTMLSelectElement).value).toBe('all');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add' }));
    expect(await screen.findByRole('rowheader', { name: 'Tunes' })).toBeTruthy();
    const puts = m.find('PUT', route);
    expect(puts[1]!.headers.get('If-Match')).toBe('"7"');
    const again = sent(m, 1);
    expect(again.purge_seq).toBe(4);
    expect(again.placements.slice(0, 2)).toEqual([placed, theirs]);
    // The same placement both times: one id, made when the dialog opened.
    expect(again.placements[2]).toEqual(sent(m, 0).placements[1]);
  });

  it('shows 422 placement_scope_unsupported inside the dialog', async () => {
    mockApi({ ...libraries([fx.placedLibrary, tunes]), [`PUT ${route}`]: { status: 422, body: { code: 'placement_scope_unsupported', status: 422 } } });
    await show();
    const dialog = await openAdd();
    await add(dialog, 'Tunes');
    expect(await within(dialog).findByText('This version places whole libraries only.')).toBeTruthy();
  });

  it("shows a 400's problems at the dialog's field and at the row they name", async () => {
    const detail = ['placements[1].tier: cold store limit is 0', 'placements[0].ref_id: no such library'].join('\n');
    mockApi({ ...libraries([fx.placedLibrary, tunes]), [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail } } });
    await show();
    const dialog = await openAdd();
    await add(dialog, 'Tunes');
    await within(dialog).findByText('The server refused the request as invalid.');
    const tier = within(dialog).getByLabelText('Tier');
    expect(document.getElementById(tier.getAttribute('aria-describedby')!)!.textContent).toBe('cold store limit is 0');
    expect(within(dialog).getByText('Home films (video, cold, all), ref_id: no such library')).toBeTruthy();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(within(rowOf('Home films')).getByText('ref_id: no such library')).toBeTruthy();
  });

  it('passes axe with a failing row and with the dialog open', async () => {
    mockApi(libraries([fx.placedLibrary, tunes]));
    await show({ ...fx.edge, status: { ...fx.edge.status!, placements: [{ id: placed.id, desired: 5, held: 2, failed: 3, desired_bytes: 5120, held_bytes: 2048 }] } });
    const run = async () => {
      const r = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
      return r.violations.map((v) => v.id);
    };
    expect(await run()).toEqual([]);
    await openAdd();
    expect(await run()).toEqual([]);
  });
});
