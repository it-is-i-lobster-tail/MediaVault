import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Search } from './Search';
import { Services } from './Services';
import { usePolicy } from './policy';

const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const stores = { [`PUT ${route}`]: (c: { body: unknown }) => ({ body: { ...(c.body as Core['EdgePolicy']), revision: (c.body as Core['EdgePolicy']).revision + 1 } }) };
const bodies = (m: ReturnType<typeof mockApi>) => m.find('PUT', route).map((c) => c.body as Core['EdgePolicy']);
const policyWith = (services: Core['EdgePolicy']['services']): Core['EdgePolicy'] => ({ ...fx.edgePolicy, services: { ...fx.edgePolicy.services, ...services } });

function Shown() {
  return <Services edgeId={fx.edge.id} policy={usePolicy(fx.edge.id)} onSaved={() => {}} />;
}
async function show() {
  render(<Shown />);
  return screen.findByRole('button', { name: 'Save services' });
}
const pick = (label: string, v: string) => userEvent.selectOptions(screen.getByLabelText(label), v);
const save = () => userEvent.click(screen.getByRole('button', { name: 'Save services' }));
/** The rule on the wire: no service may be sent with edge search unless it is serve. */
function noEdgeOutsideServe(p: Core['EdgePolicy']) {
  for (const [sv, s] of Object.entries(p.services)) if (s && 'search' in s && s.search === 'edge') expect(`${sv}:${s.mode}`).toBe(`${sv}:serve`);
}

describe('edge search rule: attack', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });
  afterEach(() => cleanup());

  it('never sends edge outside serve across rapid toggles, reverts and several services', async () => {
    const m = mockApi({ ...stores, [`GET ${route}`]: { body: policyWith({ music: { mode: 'serve', search: 'edge', index: 'all' }, audiobooks: { mode: 'serve', search: 'edge', index: 'placed' } }) } });
    await show();
    for (const mode of ['pass', 'off', 'serve', 'pass', 'serve', 'off', 'pass']) await pick('video mode', mode);
    await pick('music mode', 'pass');
    await pick('music mode', 'serve');
    await pick('audiobooks mode', 'off');
    await save();
    await screen.findByText(/^Saved as revision/);
    const p = bodies(m)[0]!;
    noEdgeOutsideServe(p);
    expect(p.services.video).toMatchObject({ mode: 'pass', search: 'core' });
    expect(p.services.music).toMatchObject({ mode: 'serve', search: 'core' });
    expect(p.services.audiobooks).toEqual({ mode: 'off' });
  });

  it('keeps core after a failed save is retried, and after a 412 reload with its fresh policy', async () => {
    let n = 0;
    const m = mockApi({
      [`PUT ${route}`]: (c: { body: unknown }) => {
        n++;
        if (n === 1) return { status: 500, body: { code: 'internal', status: 500, detail: 'boom' } };
        if (n === 2) return { status: 412, body: { code: 'precondition_failed', status: 412, detail: 'stale' } };
        return { body: { ...(c.body as Core['EdgePolicy']), revision: 9 } };
      },
      // The fresh policy another admin stored: music serve+edge.
      [`GET ${route}`]: { body: policyWith({ music: { mode: 'serve', search: 'edge', index: 'all' } }) },
    });
    await show();
    await pick('video mode', 'pass');
    await save();
    await screen.findByRole('alert');
    await save();
    await screen.findByText(/policy changed since you loaded it/);
    await save();
    await screen.findByText('Saved as revision 9.');
    for (const p of bodies(m)) noEdgeOutsideServe(p);
    expect(bodies(m)).toHaveLength(3);
  });

  it('loads stored policies with unknown modes and sends no edge search for them', async () => {
    const m = mockApi({ ...stores, [`GET ${route}`]: { body: policyWith({ music: { mode: 'weird', search: 'edge', index: 'all' }, podcasts: { search: 'edge' } } as never) } });
    await show();
    expect((screen.getByLabelText('music search') as HTMLSelectElement).value).toBe('core');
    await save();
    await screen.findByText(/^Saved as revision/);
    noEdgeOutsideServe(bodies(m)[0]!);
  });

  it('announces the line in a status region that is already there, once per service, and clears it', async () => {
    mockApi({ ...stores, [`GET ${route}`]: { body: policyWith({ music: { mode: 'serve', search: 'edge', index: 'all' } }) } });
    await show();
    const regions = screen.getAllByRole('status');
    const status = regions[0]!;
    expect(status.textContent).toBe('');
    await pick('video mode', 'pass');
    await pick('music mode', 'off');
    expect(screen.getAllByRole('status')[0]).toBe(status);
    expect(within(status).getAllByRole('listitem').map((l) => l.textContent)).toEqual([
      'Search for video moves to core: pass mode keeps nothing on the edge.',
      'Search for music moves to core: off mode keeps nothing on the edge.',
    ]);
    await save();
    await screen.findByText(/^Saved as revision/);
    expect(status.querySelector('li')).toBeNull();
  });

  it('shows no server free text in the line, and a refusal does not add one', async () => {
    mockApi({ [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail: 'services.video.search: SECRET-TEXT' } } });
    await show();
    await pick('video mode', 'pass');
    await save();
    await screen.findByText('The server refused the request as invalid.');
    expect(within(screen.getAllByRole('status')[0]!).queryByText(/SECRET/)).toBeNull();
    expect(screen.getAllByRole('status')[0]!.textContent).toBe('Search for video moves to core: pass mode keeps nothing on the edge.');
  });

  it('has no axe violations on the form after several moves', async () => {
    mockApi(stores);
    await show();
    await pick('video mode', 'pass');
    await pick('music mode', 'serve');
    const r = await axe.run(document.body, { runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21aa', 'best-practice'] }, rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  });

  it('keyboard: the search select under pass offers only core and off, and arrow keys cannot reach edge', async () => {
    mockApi();
    await show();
    await pick('music mode', 'pass');
    const sel = screen.getByLabelText('music search') as HTMLSelectElement;
    sel.focus();
    await userEvent.keyboard('{ArrowUp}{ArrowUp}{ArrowUp}');
    expect(['core', 'off']).toContain(sel.value);
  });
});

describe('the rest of the edge console with a stored edge search outside serve', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });
  afterEach(() => cleanup());

  it('Search panel offers no rebuild or drop for a stored pass+edge, off or unknown-mode service', async () => {
    const policy = policyWith({ music: { mode: 'pass', search: 'edge' }, audiobooks: { mode: 'off', search: 'edge' }, podcasts: { mode: 'weird', search: 'edge' } } as never);
    render(<Search edge={fx.edge} policy={policy} onChanged={() => {}} />);
    for (const s of ['music', 'audiobooks', 'podcasts']) {
      expect(screen.queryByRole('button', { name: `Rebuild ${s} index` })).toBeNull();
      expect(screen.queryByRole('button', { name: `Drop ${s} index` })).toBeNull();
    }
    expect(screen.getByRole('button', { name: 'Rebuild video index' })).toBeTruthy();
  });
});
