import { cleanup, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Placements } from './Placements';
import { Services } from './Services';
import { usePolicy } from './policy';

const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const stores = { [`PUT ${route}`]: (c: { body: unknown }) => ({ body: { ...(c.body as Core['EdgePolicy']), revision: (c.body as Core['EdgePolicy']).revision + 1 } }) };
const bodies = (m: ReturnType<typeof mockApi>) => m.find('PUT', route).map((c) => c.body as Core['EdgePolicy']);
const policyWith = (services: Core['EdgePolicy']['services']): Core['EdgePolicy'] => ({ ...fx.edgePolicy, services: { ...fx.edgePolicy.services, ...services } });
const edgeUnderNonServe = (svc: 'music' | 'podcasts' | 'video', mode: string) => ({ [`GET ${route}`]: { body: policyWith({ [svc]: { mode, search: 'edge', index: 'all' } } as never) } });

function Shown() {
  return <Services edgeId={fx.edge.id} policy={usePolicy(fx.edge.id)} onSaved={() => {}} />;
}
async function show() {
  render(<Shown />);
  return screen.findByRole('button', { name: 'Save services' });
}
const pick = (label: string, v: string) => userEvent.selectOptions(screen.getByLabelText(label), v);
/** The rule on the wire: no service may be sent with edge search unless it is serve. */
function noEdgeOutsideServe(p: Core['EdgePolicy']) {
  for (const [sv, s] of Object.entries(p.services)) if (s && 'search' in s && s.search === 'edge') expect(`${sv}:${s.mode}`).toBe(`${sv}:serve`);
}

describe('defects', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });
  afterEach(() => cleanup());

  it('does not keep a stale line once search is no longer moved: pass then off, or search set to off', async () => {
    mockApi(stores);
    await show();
    await pick('video mode', 'pass');
    await pick('video mode', 'off');
    // The line must not claim pass mode did it when the form now says off, or vanish wrongly; either way never name a mode the row is not in.
    const text = () => screen.getAllByRole('status')[0]!.textContent!;
    expect(text()).not.toMatch(/pass mode/);
    expect(text()).toBe('Search for video moves to core: off mode keeps nothing on the edge.');
    await pick('video mode', 'serve');
    await pick('video search', 'off');
    expect(text()).not.toMatch(/moves to core/);
  });

  it('Placements does not resend a stored edge search under pass', async () => {
    const m = mockApi({ ...stores, 'GET /core/v1/libraries': { body: { items: [fx.placedLibrary], next_cursor: null } }, ...edgeUnderNonServe('music', 'pass') });
    function P() {
      return <Placements edge={fx.edge} policy={usePolicy(fx.edge.id)} onSaved={() => {}} />;
    }
    render(<P />);
    await screen.findByRole('table', { name: 'Placements on the edge' });
    await userEvent.click(screen.getByRole('button', { name: 'Remove Home films (video, cold, all)' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: /^Remove/ }));
    await vi.waitFor(() => expect(bodies(m)).toHaveLength(1));
    noEdgeOutsideServe(bodies(m)[0]!);
    // The index scope goes with the edge search, as the server takes it only there.
    expect(bodies(m)[0]!.services.music).toEqual({ mode: 'pass', search: 'core' });
  });

});
