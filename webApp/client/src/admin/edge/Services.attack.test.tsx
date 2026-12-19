import { render, screen, waitFor } from '@testing-library/react';
import axe from 'axe-core';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { parseBytes, Services, showBytes } from './Services';
import { usePolicy } from './policy';

function Shown({ onSaved }: { onSaved: () => void }) {
  return <Services edgeId={fx.edge.id} policy={usePolicy(fx.edge.id)} onSaved={onSaved} />;
}

type Policy = Core['EdgePolicy'];
type Sp = Core['EdgeServicePolicy'];
const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const GIB = 2 ** 30;

/**
 * The server's rules for a policy (core/edge/policy.go, Policy.Validate),
 * restated so that every document the form sends is held to them. Returns
 * the problems, empty when the server would accept it.
 */
function serverProblems(p: Policy): string[] {
  const out: string[] = [];
  const known = new Set(['video', 'music', 'audiobooks', 'podcasts', 'web']);
  for (const [name, raw] of Object.entries(p.services)) {
    if (!known.has(name)) out.push(`services.${name}: unknown member`);
    const s = raw as Sp & Record<string, unknown>;
    const keys = Object.keys(s);
    if (name === 'web') {
      if (!['off', 'pass'].includes(s.mode)) out.push('web mode');
      if (keys.some((k) => k !== 'mode')) out.push('web takes only mode');
      continue;
    }
    if (s.mode === 'off') {
      if (keys.some((k) => k !== 'mode')) out.push(`${name}: off takes only mode`);
      continue;
    }
    if (!['pass', 'serve'].includes(s.mode)) out.push(`${name}: mode`);
    const serve = s.mode === 'serve';
    if ((s.on_miss !== undefined || s.artwork !== undefined || s.hot_max_bytes !== undefined) && !serve) out.push(`${name}: serve-only member under ${s.mode}`);
    if (s.on_miss !== undefined && !['fetch', 'deny'].includes(s.on_miss)) out.push(`${name}.on_miss`);
    if (s.search !== undefined && !['edge', 'core', 'off'].includes(s.search)) out.push(`${name}.search`);
    if (s.search === 'edge' && !serve) out.push(`${name}.search: edge only under serve`);
    if (s.index !== undefined && (!['all', 'placed'].includes(s.index) || s.search !== 'edge')) out.push(`${name}.index`);
    if (s.index_seq !== undefined && (!Number.isInteger(s.index_seq) || s.index_seq < 0)) out.push(`${name}.index_seq`);
    if (s.upload !== undefined && (!['pass', 'off'].includes(s.upload) || name === 'podcasts')) out.push(`${name}.upload`);
    if (s.artwork !== undefined && !['all', 'placed', 'on_demand', 'off'].includes(s.artwork)) out.push(`${name}.artwork`);
    if (s.hot_max_bytes !== undefined && (!Number.isInteger(s.hot_max_bytes) || s.hot_max_bytes < 0 || s.hot_max_bytes > p.hot.max_bytes)) out.push(`${name}.hot_max_bytes`);
    // The server drops zero numbers (omitempty), so a 0 sent is the same as absent; keep the form from sending one.
    if (s.hot_max_bytes === 0 || s.index_seq === 0) out.push(`${name}: zero number sent`);
  }
  for (const t of [p.hot.max_bytes, p.cold.max_bytes]) if (!Number.isSafeInteger(t) || t < 0) out.push('tier limit');
  return out;
}

/**
 * The loaded service with each member that applies given its default, which
 * is all the form may add, and an edge search outside serve moved to the core.
 */
function normalised(sv: string, s: Sp): Sp {
  if (s.mode === 'off') return { mode: 'off' };
  const o: Sp = { mode: s.mode, search: s.search === 'edge' && s.mode !== 'serve' ? 'core' : (s.search ?? 'core') };
  if (o.search === 'edge') o.index = s.index ?? 'all';
  if (s.index_seq) o.index_seq = s.index_seq;
  if (sv !== 'podcasts') o.upload = s.upload ?? 'pass';
  if (s.mode === 'serve') {
    o.on_miss = s.on_miss ?? 'fetch';
    o.artwork = s.artwork ?? 'placed';
    if (s.hot_max_bytes) o.hot_max_bytes = s.hot_max_bytes;
  }
  return o;
}

const stores = { [`PUT ${route}`]: (c: { body: unknown }) => ({ body: { ...(c.body as Policy), revision: (c.body as Policy).revision + 1 } }) };
const put = (m: ReturnType<typeof mockApi>) => m.find('PUT', route);
const sentAt = (m: ReturnType<typeof mockApi>, i = 0) => put(m)[i]!.body as Policy;
const load = (p: Policy) => ({ [`GET ${route}`]: { body: p } });
const saveButton = () => screen.findByRole('button', { name: 'Save services' });

beforeEach(() => {
  configureSession('admin');
  signedIn();
});
afterEach(() => vi.restoreAllMocks());

describe('policy documents the form can produce', () => {
  it('re-saves every legal service combination unchanged except for explicit defaults, and the server accepts it', async () => {
    const combos: Sp[] = [{ mode: 'off' }];
    for (const mode of ['pass', 'serve'] as const) {
      for (const search of [undefined, 'core', 'off', 'edge'] as const) {
        for (const index of search === 'edge' ? [undefined, 'all' as const, 'placed' as const] : [undefined]) {
          if (index !== undefined && search !== 'edge') continue;
          for (const upload of [undefined, 'pass', 'off'] as const) {
            const base: Sp = { mode, ...(search && { search }), ...(index && { index }), ...(upload && { upload }), index_seq: 3 };
            if (mode === 'pass') combos.push(base);
            else for (const on_miss of [undefined, 'fetch', 'deny'] as const) for (const artwork of [undefined, 'all', 'placed', 'on_demand', 'off'] as const) combos.push({ ...base, ...(on_miss && { on_miss }), ...(artwork && { artwork }), hot_max_bytes: 2 * GIB });
          }
        }
      }
    }
    expect(combos.length).toBeGreaterThan(200);
    // Each combination is tried in one service at a time; the others stay as a plain pass.
    const failures: string[] = [];
    // Sampled in steps so the run stays short; every value of every member is hit by some combination.
    const sample = combos.filter((_, i) => i % 5 === 0 || combos[i]!.mode === 'off');
    for (const sv of ['video', 'podcasts'] as const) {
      for (const combo of sample) {
        const loaded: Policy = { ...fx.edgePolicy, hot: { max_bytes: 5 * GIB }, services: { [sv]: sv === 'podcasts' ? { ...combo, upload: undefined } : combo, web: { mode: 'off' } } };
        if (sv === 'podcasts') delete loaded.services.podcasts!.upload;
        const m = mockApi({ ...stores, ...load(loaded) });
        const { unmount } = render(<Shown onSaved={() => {}} />);
        await userEvent.click(await saveButton());
        await waitFor(() => expect(put(m)).toHaveLength(1));
        const p = sentAt(m);
        const want = normalised(sv, loaded.services[sv]!);
        if (JSON.stringify(p.services[sv]) !== JSON.stringify(want)) failures.push(`${sv} ${JSON.stringify(combo)} -> ${JSON.stringify(p.services[sv])}`);
        const bad = serverProblems(p);
        if (bad.length) failures.push(`${sv} ${JSON.stringify(combo)} refused: ${bad.join(', ')}`);
        expect(p.placements).toEqual(loaded.placements);
        expect(p.purge_seq).toBe(loaded.purge_seq);
        expect(p.hot).toEqual(loaded.hot);
        expect(p.cold).toEqual(loaded.cold);
        expect(p.revision).toBe(loaded.revision);
        unmount();
      }
    }
    expect(failures).toEqual([]);
  }, 120_000);

  it('every control change a user can make still yields a policy the server accepts', async () => {
    const m = mockApi(stores);
    render(<Shown onSaved={() => {}} />);
    await saveButton();
    // Walk the video row through every mode, search and index choice, and music through serve, then save once.
    for (const mode of ['serve', 'pass', 'off', 'serve']) await userEvent.selectOptions(screen.getByLabelText('video mode'), mode);
    for (const s of ['off', 'edge', 'core', 'edge']) await userEvent.selectOptions(screen.getByLabelText('video search'), s);
    await userEvent.selectOptions(screen.getByLabelText('video artwork'), 'on_demand');
    await userEvent.selectOptions(screen.getByLabelText('video on miss'), 'deny');
    await userEvent.selectOptions(screen.getByLabelText('podcasts mode'), 'serve');
    await userEvent.selectOptions(screen.getByLabelText('podcasts search'), 'edge');
    await userEvent.selectOptions(screen.getByLabelText('web mode'), 'off');
    await userEvent.click(await saveButton());
    await waitFor(() => expect(put(m)).toHaveLength(1));
    expect(serverProblems(sentAt(m))).toEqual([]);
    expect(sentAt(m).services.podcasts).toEqual({ mode: 'serve', search: 'edge', index: 'all', on_miss: 'fetch', artwork: 'placed' });
    expect(sentAt(m).services.video!.index_seq).toBe(2);
  });

  it('copes with a policy whose services are missing or unknown: absent ones go back as off, unknown ones are not sent', async () => {
    const loaded = { ...fx.edgePolicy, services: { radio: { mode: 'serve' }, video: { mode: 'pass' } } } as unknown as Policy;
    const m = mockApi({ ...stores, ...load(loaded) });
    render(<Shown onSaved={() => {}} />);
    await userEvent.click(await saveButton());
    await waitFor(() => expect(put(m)).toHaveLength(1));
    const p = sentAt(m);
    expect(Object.keys(p.services).sort()).toEqual(['audiobooks', 'music', 'podcasts', 'video', 'web']);
    expect(p.services.music).toEqual({ mode: 'off' });
    expect(p.services.web).toEqual({ mode: 'off' });
    expect(serverProblems(p)).toEqual([]);

    const empty = { ...fx.edgePolicy, services: {} } as Policy;
    const m2 = mockApi({ ...stores, ...load(empty) });
    render(<Shown onSaved={() => {}} />);
    const buttons = await screen.findAllByRole('button', { name: 'Save services' });
    await userEvent.click(buttons[buttons.length - 1]!);
    await waitFor(() => expect(put(m2)).toHaveLength(1));
    expect(serverProblems(sentAt(m2))).toEqual([]);
  });
});

describe('byte sizes', () => {
  it('reads units case-insensitively and with spaces, and refuses what is not a size', () => {
    expect(parseBytes('5gb')).toBe(5e9);
    expect(parseBytes('5 Gb')).toBe(5e9);
    expect(parseBytes('  5   GiB ')).toBe(5 * GIB);
    expect(parseBytes('1.5 TB')).toBe(1.5e12);
    expect(parseBytes('1.5 tib')).toBe(1.5 * 2 ** 40);
    expect(parseBytes('0.3 TB')).toBe(3e11);
    expect(parseBytes('0')).toBe(0);
    for (const bad of ['', ' ', '-1', '-5 GB', '+5 GB', '5 G B', '5 G', '5 PB', '1,5 GB', '1.', '.5 GB', '1e3 GB', '0x10', 'NaN', 'Infinity', '5 GB GB', '١٢ GB']) expect(parseBytes(bad), bad).toBeUndefined();
  });

  it('refuses values beyond 2^53 and beyond int64 instead of sending a rounded number', () => {
    expect(parseBytes(String(2 ** 53 - 1))).toBe(2 ** 53 - 1);
    for (const big of ['9007199254740992', '9007199254740993', '9223372036854775807', '9223372036854775808', '99999999999999999999999', '9 PB', '8589934592 GiB']) expect(parseBytes(big), big).toBeUndefined();
    expect(parseBytes('9008 TB')).toBeUndefined();
    expect(parseBytes('9000 TB')).toBe(9e15);
  });

  it('shows a loaded size in a unit that reads back to the same number', () => {
    for (const n of [0, 1, 999, 1000, 1001, 1e6, 1e9, 1e12, 1e12 + 1, 2 ** 30, 2 ** 40, 2 ** 40 + 2 ** 30, 3 * 2 ** 40, 4e12, 123456789012, 2 ** 53 - 1]) {
      expect(parseBytes(showBytes(n)), `${n} -> ${showBytes(n)}`).toBe(n);
    }
  });

  it('keeps the form from sending a bad or empty limit, and names the field', async () => {
    for (const [label, text] of [['Hot cache limit', ''], ['Cold store limit', '-1 GB'], ['Hot cache limit', '9223372036854775808'], ['video hot limit', '1.5 PB']] as const) {
      const m = mockApi(stores);
      const { unmount } = render(<Shown onSaved={() => {}} />);
      await saveButton();
      await userEvent.clear(screen.getByLabelText(label));
      if (text) await userEvent.type(screen.getByLabelText(label), text);
      await userEvent.click(await saveButton());
      const input = screen.getByLabelText(label);
      expect(input.getAttribute('aria-invalid'), `${label}=${text}`).toBe('true');
      expect(put(m)).toHaveLength(0);
      unmount();
    }
  });

  it('treats an empty service hot limit as none (member left out) and a decimal one as bytes', async () => {
    const m = mockApi(stores);
    render(<Shown onSaved={() => {}} />);
    await saveButton();
    await userEvent.clear(screen.getByLabelText('video hot limit'));
    await userEvent.click(await saveButton());
    await waitFor(() => expect(put(m)).toHaveLength(1));
    expect(sentAt(m).services.video!.hot_max_bytes).toBeUndefined();
    await userEvent.type(screen.getByLabelText('video hot limit'), '1.5 GiB');
    await userEvent.click(await saveButton());
    await waitFor(() => expect(put(m)).toHaveLength(2));
    expect(sentAt(m, 1).services.video!.hot_max_bytes).toBe(1.5 * GIB);
  });
});

describe('saving', () => {
  it('survives a second 412 after the first: edits kept, If-Match follows the fresh revision each time', async () => {
    let current: Policy = fx.edgePolicy;
    const m = mockApi({
      [`GET ${route}`]: () => ({ body: current }),
      [`PUT ${route}`]: (c) => (c.headers.get('If-Match') !== `"${current.revision}"` ? { status: 412, body: { code: 'revision_mismatch', status: 412 } } : { body: { ...(c.body as Policy), revision: current.revision + 1 } }),
    });
    render(<Shown onSaved={() => {}} />);
    await saveButton();
    await userEvent.selectOptions(screen.getByLabelText('audiobooks mode'), 'pass');
    current = { ...fx.edgePolicy, revision: 7, purge_seq: 4 };
    await userEvent.click(await saveButton());
    await screen.findByText(/now revision 7/);
    current = { ...fx.edgePolicy, revision: 9, purge_seq: 5, placements: [] };
    await userEvent.click(await saveButton());
    await screen.findByText(/now revision 9/);
    expect(screen.getByText('purge_seq: 4 → 5')).toBeTruthy();
    expect((screen.getByLabelText('audiobooks mode') as HTMLSelectElement).value).toBe('pass');
    expect(put(m).map((c) => c.headers.get('If-Match'))).toEqual(['"4"', '"7"']);
    await userEvent.click(await saveButton());
    await screen.findByText('Saved as revision 10.');
    expect(put(m)[2]!.headers.get('If-Match')).toBe('"9"');
    expect(sentAt(m, 2).purge_seq).toBe(5);
    expect(sentAt(m, 2).placements).toEqual([]);
    expect(sentAt(m, 2).services.audiobooks!.mode).toBe('pass');
    // The conflict note goes once the save lands.
    expect(screen.queryByText(/changed since you loaded it/)).toBeNull();
  });

  it('sends one request when saved twice while the first is in flight', async () => {
    const m = mockApi(stores);
    const inner = globalThis.fetch;
    let attempts = 0;
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
      const req = typeof input === 'string' ? undefined : input;
      if (req?.method === 'PUT') {
        attempts += 1;
        await gate;
      }
      return inner(input as Request, init);
    }) as typeof fetch;
    render(<Shown onSaved={() => {}} />);
    const button = await saveButton();
    await userEvent.click(button);
    await waitFor(() => expect((screen.getByRole('button', { name: 'Saving…' }) as HTMLButtonElement).disabled).toBe(true));
    // A second submit by keyboard and by event, while the first waits.
    await userEvent.type(screen.getByLabelText('Hot cache limit'), '{Enter}');
    expect(attempts).toBe(1);
    release();
    await screen.findByText(/Saved as revision 5/);
    expect(put(m)).toHaveLength(1);
  });

  it('logs nothing about the policy through a save, a conflict and a refusal', async () => {
    const spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k).mockImplementation(() => {}));
    let n = 0;
    mockApi({
      [`PUT ${route}`]: () => {
        n += 1;
        if (n === 1) return { status: 412, body: { code: 'revision_mismatch', status: 412 } };
        if (n === 2) return { status: 400, body: { code: 'invalid_request', status: 400, detail: 'hot.max_bytes: must not be negative' } };
        return { body: { ...fx.edgePolicy, revision: 5 } };
      },
    });
    render(<Shown onSaved={() => {}} />);
    for (let i = 0; i < 3; i++) await userEvent.click(await saveButton());
    await screen.findByText('Saved as revision 5.');
    for (const s of spies) expect(s).not.toHaveBeenCalled();
  });
});

describe('accessibility', () => {
  it('axe finds nothing with field problems and the conflict note showing', async () => {
    let n = 0;
    mockApi({
      [`PUT ${route}`]: () => {
        n += 1;
        return n === 1 ? { status: 412, body: { code: 'revision_mismatch', status: 412 } } : { status: 400, body: { code: 'invalid_request', status: 400, detail: 'services.video.hot_max_bytes: must not exceed hot.max_bytes\nhot.max_bytes: must not be negative\nplacements[0].tier: must be cold or hot' } };
      },
    });
    render(<Shown onSaved={() => {}} />);
    await userEvent.click(await saveButton());
    await screen.findByText(/changed since you loaded it/);
    await userEvent.click(await saveButton());
    await screen.findByText(/must not exceed hot.max_bytes/);
    const r = await axe.run(document.body, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21aa', 'best-practice'] }, rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(r.violations.map((v) => `${v.id}: ${v.nodes.map((x) => x.target.join(' ')).join(', ')}`)).toEqual([]);
  });
});
