import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, getSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn, type Call } from '../../test/mockApi';
import { Placements } from './Placements';
import { usePolicy } from './policy';
import { Services } from './Services';

type Policy = Core['EdgePolicy'];
type Placement = Core['EdgePlacement'];
type Library = Core['Library'];

const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const placed = fx.edgePolicy.placements[0]!;
const lib = (n: number, name: string, kind: Library['kind'] = 'movies'): Library => ({ ...fx.placedLibrary, id: `5555555${n % 10}-5555-4555-8555-${String(n).padStart(12, '0')}`, name, kind });
const libraries = (items: Library[], next_cursor: string | null = null) => ({ 'GET /core/v1/libraries': { body: { items, next_cursor } } });
const place = (n: number, library: Library, tier: Placement['tier'] = 'cold'): Placement => ({ id: `77777777-7777-4777-8777-${String(n).padStart(12, '0')}`, service: 'video', scope: 'library', ref_id: library.id, tier, objects: 'originals' });
const withPlacements = (placements: Placement[], more: Partial<Policy> = {}): Policy => ({ ...fx.edgePolicy, ...more, placements });

/** A server with one stored policy: If-Match is checked, a stored policy takes the next revision. */
function server(initial: Policy = fx.edgePolicy) {
  const s = { current: initial, puts: [] as { match: string | null; body: Policy }[] };
  const routes = {
    [`GET ${route}`]: () => ({ body: s.current }),
    [`PUT ${route}`]: (c: { headers: Headers; body: unknown }) => {
      s.puts.push({ match: c.headers.get('If-Match'), body: c.body as Policy });
      if (c.headers.get('If-Match') !== `"${s.current.revision}"`) return { status: 412, body: { code: 'revision_mismatch', status: 412 } };
      s.current = { ...(c.body as Policy), revision: s.current.revision + 1 };
      return { body: s.current };
    },
  };
  return { s, routes };
}

function Shown({ edge = fx.edge }: { edge?: Core['Edge'] }) {
  return <Placements edge={edge} policy={usePolicy(edge.id)} onSaved={() => {}} />;
}

/** Both panels on one card, sharing the policy load as Edge.tsx does. */
function Both() {
  const policy = usePolicy(fx.edge.id);
  return (
    <>
      <Services edgeId={fx.edge.id} policy={policy} onSaved={policy.reload} />
      <Placements edge={fx.edge} policy={policy} onSaved={policy.reload} />
    </>
  );
}

const table = () => screen.findByRole('table', { name: 'Placements on the edge' });
async function show(edge?: Core['Edge']) {
  render(<Shown edge={edge} />);
  await table();
}
const openAdd = async () => {
  await userEvent.click(screen.getByRole('button', { name: 'Add placement' }));
  return screen.getByRole('alertdialog');
};
async function pick(dialog: HTMLElement, libraryId: string, tier = 'cold') {
  await userEvent.selectOptions(within(dialog).getByLabelText('Library'), libraryId);
  await userEvent.selectOptions(within(dialog).getByLabelText('Tier'), tier);
}
const addIn = (dialog: HTMLElement) => userEvent.click(within(dialog).getByRole('button', { name: 'Add' }));
const rowOf = (name: string | RegExp) => screen.getByRole('rowheader', { name }).closest('tr')!;

let spies: ReturnType<typeof vi.spyOn>[] = [];
// A test that documents a defect looks at the console itself: its own failure is the finding.
let checkQuiet = true;
beforeEach(() => {
  configureSession('admin');
  signedIn();
  checkQuiet = true;
  spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k));
});
afterEach(() => {
  const calls = spies.flatMap((s) => s.mock.calls);
  spies.forEach((s) => s.mockRestore());
  if (checkQuiet) expect(calls).toEqual([]);
});

describe('Services after the shared policy.ts refactor', () => {
  it('a services save after a placements save uses the new revision and keeps the new placement', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    render(<Both />);
    await table();
    const dialog = await openAdd();
    await pick(dialog, tunes.id, 'hot');
    await addIn(dialog);
    await screen.findByRole('rowheader', { name: 'Tunes' });
    await waitFor(() => expect(screen.getByText(/Revision 5\./)).toBeTruthy());
    await userEvent.selectOptions(screen.getByLabelText('video on miss'), 'deny');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText(/Saved as revision 6/);
    expect(s.puts.map((p) => p.match)).toEqual(['"4"', '"5"']);
    expect(s.puts[1]!.body.placements).toHaveLength(2);
    expect(s.puts[1]!.body.services.video).toMatchObject({ on_miss: 'deny' });
    expect(s.current.placements.map((p) => p.ref_id)).toEqual([placed.ref_id, tunes.id]);
  });
});

describe('two panels, one policy', () => {
  it('a 412 between a Services save and a Placements save loses neither change', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    render(<Both />);
    await table();
    // Services form edited, not saved; a placement lands first.
    await userEvent.selectOptions(screen.getByLabelText('video on miss'), 'deny');
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await screen.findByRole('rowheader', { name: 'Tunes' });
    // The services save is from revision 4 and meets the 412.
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText(/changed since you loaded it/);
    expect(s.puts.map((p) => p.match)).toEqual(['"4"', '"4"']);
    expect(s.current.services.video).toMatchObject({ on_miss: 'fetch' });
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText(/Saved as revision 6/);
    expect(s.puts[2]!.match).toBe('"5"');
    expect(s.current.services.video).toMatchObject({ on_miss: 'deny' });
    expect(s.current.placements.map((p) => p.ref_id)).toEqual([placed.ref_id, tunes.id]);
    expect(screen.getByRole('rowheader', { name: 'Tunes' })).toBeTruthy();
  });

  it('a Placements save after a Services save, with a third party saving in between, keeps all three', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    render(<Both />);
    await table();
    const dialog = await openAdd();
    await pick(dialog, tunes.id, 'hot');
    // While the dialog is open: Services saves (rev 5), then another admin purges (rev 6).
    await act(async () => {
      s.current = { ...s.current, revision: 5, services: { ...s.current.services, video: { ...s.current.services.video!, on_miss: 'deny' } } };
      s.current = { ...s.current, revision: 6, purge_seq: 9 };
    });
    // The dialog was opened on revision 4, so the first try meets the 412; the retry carries the choice.
    await addIn(dialog);
    await within(dialog).findByText(/now revision 6/);
    await addIn(dialog);
    await screen.findByRole('rowheader', { name: 'Tunes' });
    expect(s.puts.map((p) => p.match)).toEqual(['"4"', '"6"']);
    expect(s.current.revision).toBe(7);
    expect(s.current.purge_seq).toBe(9);
    expect(s.current.services.video).toMatchObject({ on_miss: 'deny' });
    expect(s.current.placements.map((p) => p.ref_id)).toEqual([placed.ref_id, tunes.id]);
  });

  it('a Placements 412 followed by Services edits: the retry carries the other admin’s change', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    render(<Both />);
    await table();
    s.current = { ...fx.edgePolicy, revision: 7, hot: { max_bytes: 1 * 2 ** 30 } };
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await within(dialog).findByText(/now revision 7/);
    await addIn(dialog);
    await screen.findByRole('rowheader', { name: 'Tunes' });
    expect(s.puts.map((p) => p.match)).toEqual(['"4"', '"7"']);
    expect(s.current.hot.max_bytes).toBe(2 ** 30);
  });
});

describe('library names are text, whatever they hold', () => {
  const hostile = ['<img src=x onerror="document.title=1">', '<script>document.title=1</script>', '&lt;b&gt;bold&lt;/b&gt;', 'x'.repeat(4000), 'שלום עולם‏ mixed', '', '   '];
  const libs = hostile.map((n, i) => lib(10 + i, n));

  it('renders them in the table, the dialog and the picker as text, never as elements', async () => {
    const policy = withPlacements(libs.map((l, i) => place(10 + i, l)));
    mockApi({ ...libraries(libs), [`GET ${route}`]: { body: policy } });
    const { container } = render(<Shown />);
    await table();
    expect(container.querySelector('img, script, b')).toBeNull();
    const heads = screen.getAllByRole('rowheader');
    expect(heads.map((h) => h.textContent)).toEqual(hostile);
    await userEvent.click(screen.getByRole('button', { name: new RegExp('^Remove <img') }));
    const rm = screen.getByRole('alertdialog');
    expect(rm.querySelector('img, script, b')).toBeNull();
    expect(within(rm).getByText(/<img src=x/)).toBeTruthy();
    await userEvent.click(within(rm).getByRole('button', { name: 'Cancel' }));
    const dialog = await openAdd();
    expect(dialog.querySelector('img, script, b')).toBeNull();
    expect(within(within(dialog).getByLabelText('Library')).getAllByRole('option')).toHaveLength(hostile.length + 1);
    expect(document.title).not.toBe('1');
  });

  // Defect: names reach the dialog's paragraphs and lists as bare text, and the aria-label and table
  // header unisolated, where every other panel uses <Name> and plain() (components/ui.tsx).
  it.fails('isolates a right-to-left name from the text around it, as <Name> does elsewhere', async () => {
    checkQuiet = false;
    const rtl = lib(30, 'abc\u202Egnp.exe');
    mockApi({ ...libraries([rtl]), [`GET ${route}`]: { body: withPlacements([place(30, rtl)]) } });
    await show();
    expect(rowOf(/abc/).querySelector('bdi')).not.toBeNull();
    await userEvent.click(screen.getByRole('button', { name: /^Remove / }));
    const dialog = screen.getByRole('alertdialog');
    expect(dialog.querySelector('bdi')).not.toBeNull();
  });

  it.fails('keeps a bidi control out of the remove button’s accessible name and the dialog text', async () => {
    checkQuiet = false;
    const rtl = lib(30, 'abc\u202Egnp.exe');
    mockApi({ ...libraries([rtl]), [`GET ${route}`]: { body: withPlacements([place(30, rtl)]) } });
    await show();
    const btn = screen.getByRole('button', { name: /^Remove / });
    expect(btn.getAttribute('aria-label')).not.toMatch(/[\u202A-\u202E\u2066-\u2069]/);
  });

  // Defect: a long unbroken name in the remove dialog's paragraph has no overflow-wrap (only th/td, bdi.name, h2 have).
  it.fails('wraps a very long unbroken name inside the remove dialog', async () => {
    checkQuiet = false;
    const long = lib(31, 'y'.repeat(4000));
    mockApi({ ...libraries([long]), [`GET ${route}`]: { body: withPlacements([place(31, long)]) } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove / }));
    const p = within(screen.getByRole('alertdialog')).getByText(/yyyy/);
    expect(p.closest('bdi.name, .name')).not.toBeNull();
  });

  it('an empty or blank name leaves a row an admin can still tell apart and act on', async () => {
    const blank = lib(32, '');
    mockApi({ ...libraries([blank]), [`GET ${route}`]: { body: withPlacements([place(32, blank)]) } });
    await show();
    const btn = screen.getByRole('button', { name: /^Remove/ });
    expect(btn.getAttribute('aria-label')).toBe('Remove  (video, cold, originals)');
    await userEvent.click(btn);
    expect(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' })).toBeTruthy();
  });

  // Defect: a library with an empty name yields an empty row header cell (axe: empty-table-header).
  it.fails('has no empty row header for a library with an empty name', async () => {
    checkQuiet = false;
    const blank = lib(32, '');
    mockApi({ ...libraries([blank]), [`GET ${route}`]: { body: withPlacements([place(32, blank)]) } });
    await show();
    const r = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  });
});

describe('server problems name placements by index', () => {
  const [a, b, c] = [lib(1, 'Alpha'), lib(2, 'Bravo'), lib(3, 'Charlie')];
  const three = withPlacements([place(1, a), place(2, b), place(3, c, 'hot')]);

  it('after a remove shifted the indices, a 400 for placements[0] lands on the row that was second', async () => {
    mockApi({ ...libraries([a, b, c]), [`GET ${route}`]: { body: three }, [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements[0].ref_id: no such library\nplacements[1].objects: must be originals or all' } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    const dialog = await screen.findByRole('alertdialog');
    await within(dialog).findByText('Bravo (video, cold, originals), ref_id: no such library');
    expect(within(dialog).getByText('Charlie (video, hot, originals), objects: must be originals or all')).toBeTruthy();
    expect(within(dialog).queryByText(/Alpha \(video, cold, originals\),/)).toBeNull();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(within(rowOf(/^Bravo/)).getByText('ref_id: no such library')).toBeTruthy();
    expect(within(rowOf(/^Charlie/)).getByText('objects: must be originals or all')).toBeTruthy();
    expect(rowOf(/^Alpha/).textContent).not.toMatch(/no such library/);
  });

  it('a 422 placement_scope_unsupported for placements[2] names the added row, not the third existing one', async () => {
    const d = lib(4, 'Delta');
    mockApi({ ...libraries([a, b, c, d]), [`GET ${route}`]: { body: withPlacements([place(1, a), place(2, b)]) }, [`PUT ${route}`]: { status: 422, body: { code: 'placement_scope_unsupported', status: 422, detail: 'placements[2].scope: only whole libraries can be placed in this version' } } });
    await show();
    const dialog = await openAdd();
    await pick(dialog, d.id);
    await addIn(dialog);
    const lib2 = await within(dialog).findByLabelText('Library');
    expect(document.getElementById(lib2.getAttribute('aria-describedby')!)!.textContent).toBe('only whole libraries can be placed in this version');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByText(/only whole libraries/)).toBeNull();
  });

  it('a problem for an index past the list, and one for the list itself, are shown as the server wrote them', async () => {
    mockApi({ ...libraries([a, b]), [`GET ${route}`]: { body: withPlacements([place(1, a)]) }, [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements[9].tier: must be cold or hot\nplacements: at most 1000\nno colon here' } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    const dialog = await screen.findByRole('alertdialog');
    await within(dialog).findByText('placements[9].tier: must be cold or hot');
    expect(within(dialog).getByText('placements: at most 1000')).toBeTruthy();
    expect(within(dialog).queryByText(/no colon here/)).toBeNull();
  });

  // Defect: ProblemList and Conflict key their items by line text, so two identical lines warn about duplicate keys.
  it.fails('two identical problem lines do not log a React key warning', async () => {
    checkQuiet = false;
    mockApi({ ...libraries([a]), [`GET ${route}`]: { body: withPlacements([place(1, a)]) }, [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements: at most 1000\nplacements: at most 1000' } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    await screen.findAllByText(/at most 1000/);
    expect(spies.flatMap((s) => s.mock.calls)).toEqual([]);
  });

  // Defect: Conflict keys its <li>s by line text, so two added placements that read alike (an unread library, or two
  // libraries sharing a name, with the same tier and objects) log a duplicate-key error and may drop a line.
  it.fails('a 412 that lists two placements alike (same name, tier, objects) does not log a key warning', async () => {
    checkQuiet = false;
    // Two admins each placed the same library and tier with different ids: the server accepts that only
    // if the lists never met, but a 412 listing shows both lines identical.
    const twin = (n: number) => ({ ...place(n, a), id: `77777777-7777-4777-8777-0000000000${n}` });
    const { s, routes } = server();
    mockApi({ ...libraries([a, fx.placedLibrary]), ...routes });
    await show();
    s.current = { ...fx.edgePolicy, revision: 7, placements: [placed, twin(41), twin(42)] };
    const dialog = await openAdd();
    await pick(dialog, a.id, 'hot');
    await addIn(dialog);
    await within(dialog).findByText(/now revision 7/);
    expect(spies.flatMap((x) => x.mock.calls)).toEqual([]);
  });
});

describe('a double click sends once', () => {
  it('double click on Add', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    await show();
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await userEvent.dblClick(within(dialog).getByRole('button', { name: 'Add' }));
    await screen.findByRole('rowheader', { name: 'Tunes' });
    expect(s.puts).toHaveLength(1);
    expect(s.current.placements).toHaveLength(2);
  });

  it('double click on Remove', async () => {
    const { s, routes } = server();
    mockApi(routes);
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Home films/ }));
    await userEvent.dblClick(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    await screen.findByText(/Nothing placed/);
    expect(s.puts).toHaveLength(1);
  });

  it('double click on the panel’s Add placement button opens one dialog', async () => {
    mockApi();
    await show();
    await userEvent.dblClick(screen.getByRole('button', { name: 'Add placement' }));
    expect(screen.getAllByRole('alertdialog')).toHaveLength(1);
  });

  it('Enter pressed twice in the dialog sends once', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    await show();
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    within(dialog).getByRole('button', { name: 'Add' }).focus();
    await userEvent.keyboard('{Enter}{Enter}');
    await screen.findByRole('rowheader', { name: 'Tunes' });
    expect(s.puts).toHaveLength(1);
  });
});

describe('failures keep the dialog and the session', () => {
  const cases: [string, () => { status?: number; body?: unknown; headers?: Record<string, string> }][] = [
    ['500', () => ({ status: 500, body: { code: 'internal', status: 500 } })],
    ['503', () => ({ status: 503, body: { code: 'unavailable', status: 503 } })],
    ['429', () => ({ status: 429, body: { code: 'rate_limited', status: 429 }, headers: { 'Retry-After': '3' } })],
    [
      'a network failure',
      () => {
        throw new TypeError('Failed to fetch');
      },
    ],
  ];
  for (const [name, answer] of cases) {
    it(`${name} on Add: the dialog stays with an error, still signed in, and a retry works`, async () => {
      const tunes = lib(2, 'Tunes', 'music');
      const ok = server();
      let fail = true;
      const refs = mockApi({ ...libraries([fx.placedLibrary, tunes]), ...ok.routes, [`PUT ${route}`]: (c: Call) => (fail ? answer() : ok.routes[`PUT ${route}`]!(c)) });
      await show();
      const dialog = await openAdd();
      await pick(dialog, tunes.id);
      await addIn(dialog);
      await within(dialog).findByRole('alert');
      expect(screen.getByRole('alertdialog')).toBe(dialog);
      expect(getSession().status).toBe('signed-in');
      expect(refs.find('POST', '/core/v1/auth/sign-out')).toHaveLength(0);
      expect(within(dialog).getByRole('button', { name: 'Add' }).hasAttribute('disabled')).toBe(false);
      expect((within(dialog).getByLabelText('Library') as HTMLSelectElement).value).toBe(tunes.id);
      fail = false;
      await addIn(dialog);
      await screen.findByRole('rowheader', { name: 'Tunes' });
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });

    it(`${name} on Remove: the dialog stays with an error, still signed in`, async () => {
      mockApi({ [`PUT ${route}`]: answer });
      await show();
      await userEvent.click(screen.getByRole('button', { name: /^Remove Home films/ }));
      const dialog = screen.getByRole('alertdialog');
      await userEvent.click(within(dialog).getByRole('button', { name: 'Remove' }));
      await within(dialog).findByRole('alert');
      expect(getSession().status).toBe('signed-in');
      expect(screen.getByRole('rowheader', { name: 'Home films' })).toBeTruthy();
    });
  }

  it('a network failure while reloading after a 412 keeps the dialog and the choice', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    let gets = 0;
    mockApi({
      ...libraries([fx.placedLibrary, tunes]),
      [`GET ${route}`]: () => {
        if (++gets > 1) throw new TypeError('Failed to fetch');
        return { body: fx.edgePolicy };
      },
      [`PUT ${route}`]: { status: 412, body: { code: 'revision_mismatch', status: 412 } },
    });
    await show();
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await within(dialog).findByRole('alert');
    expect(getSession().status).toBe('signed-in');
    expect((within(dialog).getByLabelText('Library') as HTMLSelectElement).value).toBe(tunes.id);
  });
});

describe('the 1000 limit', () => {
  const many = (n: number) => Array.from({ length: n }, (_, i) => place(100 + i, fx.placedLibrary, i % 2 ? 'hot' : 'cold')).map((p, i) => ({ ...p, ref_id: `66666666-6666-4666-8666-${String(i).padStart(12, '0')}` }));
  const tunes = lib(2, 'Tunes', 'music');

  it('the 1000th placement is sent', async () => {
    const { s, routes } = server(withPlacements(many(999)));
    mockApi({ ...libraries([tunes]), ...routes });
    await show();
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await waitFor(() => expect(s.puts).toHaveLength(1));
    expect(s.puts[0]!.body.placements).toHaveLength(1000);
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  });

  it('the 1001st is refused before sending, and removing one makes room', async () => {
    const { s, routes } = server(withPlacements(many(1000)));
    mockApi({ ...libraries([tunes]), ...routes });
    await show();
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    expect(within(dialog).getByRole('alert').textContent).toBe('The policy holds at most 1000 placements; remove one first.');
    expect(s.puts).toHaveLength(0);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await userEvent.click(screen.getAllByRole('button', { name: /^Remove / })[0]!);
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(s.puts).toHaveLength(1));
    expect(s.puts[0]!.body.placements).toHaveLength(999);
    const again = await openAdd();
    await pick(again, tunes.id);
    await addIn(again);
    await waitFor(() => expect(s.puts).toHaveLength(2));
    expect(s.puts[1]!.body.placements).toHaveLength(1000);
  });

  it('a 412 that brings the list to 1000 refuses the retry before sending', async () => {
    checkQuiet = false; // 990 alike "added" lines hit the Conflict key defect above; this test is about the limit.
    const { s, routes } = server(withPlacements(many(10)));
    mockApi({ ...libraries([tunes]), ...routes });
    await show();
    s.current = { ...s.current, revision: 9, placements: many(1000) };
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await within(dialog).findByText(/now revision 9/);
    await addIn(dialog);
    expect(within(dialog).getByText('The policy holds at most 1000 placements; remove one first.')).toBeTruthy();
    expect(s.puts).toHaveLength(1);
  });

  it('a duplicate that arrives with a 412 is refused on the retry, with the choice kept', async () => {
    const { s, routes } = server();
    mockApi({ ...libraries([fx.placedLibrary, tunes]), ...routes });
    await show();
    s.current = { ...fx.edgePolicy, revision: 7, placements: [placed, place(50, tunes, 'cold')] };
    const dialog = await openAdd();
    await pick(dialog, tunes.id, 'cold');
    await addIn(dialog);
    await within(dialog).findByText(/now revision 7/);
    await addIn(dialog);
    expect(within(dialog).getByText('Tunes is already placed in the cold tier.')).toBeTruthy();
    expect(s.puts).toHaveLength(1);
  });
});

describe('the library picker pages', () => {
  const far = lib(60, 'Far away');
  const paged = { 'GET /core/v1/libraries': (c: { query: URLSearchParams }) => ({ body: c.query.get('cursor') ? { items: [far], next_cursor: null } : { items: [fx.placedLibrary], next_cursor: 'p2' } }) };

  it('a placement on an unread page names itself after Load more', async () => {
    mockApi({ ...paged, [`GET ${route}`]: { body: withPlacements([place(60, far)]) } });
    await show();
    expect(screen.getByRole('rowheader', { name: 'a library not on the pages read yet' })).toBeTruthy();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('rowheader', { name: 'Far away' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Remove Far away (video, cold, originals)' })).toBeTruthy();
  });

  it('Load more inside the dialog resolves the same row behind it', async () => {
    mockApi({ ...paged, [`GET ${route}`]: { body: withPlacements([place(60, far)]) } });
    await show();
    const dialog = await openAdd();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Load more' }));
    await within(dialog).findByRole('option', { name: /^Far away / });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.getByRole('rowheader', { name: 'Far away' })).toBeTruthy();
  });

  it('a failed second page leaves the name unread, shows the error and no sign-out', async () => {
    let fail = true;
    mockApi({ 'GET /core/v1/libraries': (c: { query: URLSearchParams }) => (c.query.get('cursor') ? (fail ? { status: 500, body: { code: 'internal', status: 500 } } : { body: { items: [far], next_cursor: null } }) : { body: { items: [fx.placedLibrary], next_cursor: 'p2' } }), [`GET ${route}`]: { body: withPlacements([place(60, far)]) } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByRole('alert');
    expect(getSession().status).toBe('signed-in');
    expect(screen.getByRole('rowheader', { name: 'a library not on the pages read yet' })).toBeTruthy();
    fail = false;
    // Retry reads from the first page again, so the name is still on the next one.
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('rowheader', { name: 'Far away' })).toBeTruthy();
  });

  it('a double click on Load more reads one page', async () => {
    const m = mockApi({ ...paged, [`GET ${route}`]: { body: withPlacements([place(60, far)]) } });
    await show();
    await userEvent.dblClick(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByRole('rowheader', { name: 'Far away' });
    expect(m.find('GET', '/core/v1/libraries')).toHaveLength(2);
  });
});

describe('library kinds and services', () => {
  const kinds: [Library['kind'], Core['EdgeService']][] = [
    ['movies', 'video'],
    ['shows', 'video'],
    ['youtube', 'video'],
    ['music', 'music'],
    ['audiobooks', 'audiobooks'],
    ['podcasts', 'podcasts'],
  ];
  for (const [kind, service] of kinds) {
    it(`${kind} is placed as ${service}`, async () => {
      const l = lib(70, `A ${kind} library`, kind);
      const { s, routes } = server();
      mockApi({ ...libraries([l]), ...routes });
      await show();
      const dialog = await openAdd();
      await pick(dialog, l.id);
      expect(within(dialog).getByText(new RegExp(`Service: ${service}\\.`))).toBeTruthy();
      await addIn(dialog);
      await waitFor(() => expect(s.puts).toHaveLength(1));
      expect(s.puts[0]!.body.placements[1]).toMatchObject({ service, scope: 'library', ref_id: l.id });
    });
  }

  // Defect: SERVICE_OF[kind] is undefined for a kind this build does not know, so the picker prints "undefined"
  // and choosing it says "Choose a library." although one is chosen.
  it.fails('an unknown kind is labelled honestly and refused with a reason, sending nothing', async () => {
    checkQuiet = false;
    const odd = lib(71, 'Comics', 'comics' as Library['kind']);
    const { s, routes } = server();
    mockApi({ ...libraries([odd]), ...routes });
    await show();
    const dialog = await openAdd();
    const option = within(dialog).getByRole('option', { name: /^Comics / });
    expect(option.textContent).not.toMatch(/undefined/);
    await pick(dialog, odd.id);
    await addIn(dialog);
    expect(within(dialog).queryByText('Choose a library.')).toBeNull();
    expect(s.puts).toHaveLength(0);
  });

  it('an unknown kind sends nothing and does not throw', async () => {
    const odd = lib(71, 'Comics', 'comics' as Library['kind']);
    const { s, routes } = server();
    mockApi({ ...libraries([odd]), ...routes });
    await show();
    const dialog = await openAdd();
    await pick(dialog, odd.id);
    await addIn(dialog);
    expect(s.puts).toHaveLength(0);
    expect(screen.getByRole('alertdialog')).toBe(dialog);
  });

  it('a placement whose stored service differs from its library’s kind is shown as stored', async () => {
    const l = lib(72, 'Tunes', 'music');
    mockApi({ ...libraries([l]), [`GET ${route}`]: { body: withPlacements([{ ...place(72, l), service: 'video' }]) } });
    await show();
    expect(within(rowOf('Tunes')).getAllByRole('cell')[0]!.textContent).toBe('video');
  });
});

describe('what an admin sees stays server text', () => {
  it('shows a problem line carrying markup as text, and never a title or path from anywhere else', async () => {
    const a = lib(1, 'Alpha');
    const detail = 'placements[0].ref_id: <img src=x onerror=alert(1)> /srv/vault/secret.db\nopen /srv/vault/secret.db: permission denied';
    mockApi({ ...libraries([a]), [`GET ${route}`]: { body: withPlacements([place(1, a)]) }, [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    const dialog = await screen.findByRole('alertdialog');
    await within(dialog).findByText(/<img src=x/);
    expect(dialog.querySelector('img')).toBeNull();
    // The second line parses as a "field" of its own: it is the server's own line, shown whole.
    expect(within(dialog).getByText('open /srv/vault/secret.db: permission denied')).toBeTruthy();
  });

  it('a non-ApiError reaches the dialog as the generic message, never its text', async () => {
    const a = lib(1, 'Alpha');
    mockApi({
      ...libraries([a]),
      [`GET ${route}`]: { body: withPlacements([place(1, a)]) },
      [`PUT ${route}`]: () => {
        throw new TypeError('secret path /home/x failed for Alpha');
      },
    });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    const dialog = await screen.findByRole('alertdialog');
    await within(dialog).findByRole('alert');
    expect(dialog.textContent).not.toMatch(/secret path/);
  });
});

describe('accessibility', () => {
  const axeIds = async () => (await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } })).violations.map((v) => `${v.id}`);
  const failing = { ...fx.edge, status: { ...fx.edge.status!, placements: [{ id: placed.id, desired: 5, held: 2, failed: 3 }] } };

  it('passes axe with a failing row and the add dialog in a 400, a 412 and an error state', async () => {
    const tunes = lib(2, 'Tunes', 'music');
    let mode: 'bad' | 'stale' = 'bad';
    mockApi({
      ...libraries([fx.placedLibrary, tunes]),
      [`PUT ${route}`]: () => (mode === 'bad' ? { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements[1].tier: no\nplacements[1].ref_id: no\nplacements[0].objects: no\nplacements: at most 1000' } } : { status: 412, body: { code: 'revision_mismatch', status: 412 } }),
    });
    await show(failing);
    const dialog = await openAdd();
    await pick(dialog, tunes.id);
    await addIn(dialog);
    await within(dialog).findByText('The server refused the request as invalid.');
    expect(await axeIds()).toEqual([]);
    mode = 'stale';
    await addIn(dialog);
    await within(dialog).findByText(/changed since you loaded it/);
    expect(await axeIds()).toEqual([]);
  });

  it('passes axe in the remove dialog with a problem and a server error', async () => {
    mockApi({ [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements[0].ref_id: no such library' } } });
    await show(failing);
    await userEvent.click(screen.getByRole('button', { name: /^Remove Home films/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    await within(screen.getByRole('alertdialog')).findByText(/ref_id: no such library/);
    expect(await axeIds()).toEqual([]);
  });

  it('the failing state is text, not only colour, and the dialog is modal, named and focused inside', async () => {
    mockApi();
    await show(failing);
    const cells = within(rowOf('Home films')).getAllByRole('cell').map((c) => c.textContent);
    expect(cells.slice(3, 6)).toEqual(['5', '2', '3 failing']);
    const dialog = await openAdd();
    expect(dialog.getAttribute('aria-modal')).toBe('true');
    expect(within(dialog).getByRole('heading', { name: 'Add a placement' })).toBeTruthy();
    expect(dialog.getAttribute('aria-labelledby')).toBeTruthy();
    expect(dialog.contains(document.activeElement)).toBe(true);
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Add placement' }));
  });

  // Finding: a refusal's problem lines (ProblemList) are a plain <ul> that is not announced,
  // whereas the 412 notice and the generic error are role=alert; a screen-reader user hears only the generic line.
  it.fails('announces the server’s problem lines, not only the generic "refused" line', async () => {
    checkQuiet = false;
    const a = lib(1, 'Alpha');
    const b = lib(2, 'Bravo');
    mockApi({ ...libraries([a, b]), [`GET ${route}`]: { body: withPlacements([place(1, a), place(2, b)]) }, [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'placements[0].ref_id: no such library' } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: /^Remove Alpha/ }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Remove' }));
    const line = await screen.findByText('Bravo (video, cold, originals), ref_id: no such library');
    expect(line.closest('[role="alert"], [role="status"], [aria-live]')).not.toBeNull();
  });
});
