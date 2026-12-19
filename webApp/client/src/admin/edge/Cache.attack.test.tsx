import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, getSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Cache, ERROR_MAX, PURGE_POLL_MS } from './Cache';

const GiB = 2 ** 30;
const purgeRoute = `/core/v1/admin/edges/${fx.edge.id}/purge`;
const noop = () => {};

function edgeWith(status: Partial<Core['EdgeStatus']>, more: Partial<Core['Edge']> = {}): Core['Edge'] {
  return { ...fx.edge, ...more, status: { ...fx.edge.status!, ...status } };
}
const hot = (service: Core['EdgeServiceStatus']['service'], bytes: number, extra: Partial<Core['EdgeServiceStatus']> = {}): Core['EdgeServiceStatus'] => ({ service, tier: 'hot', bytes, objects: 1, hits: 0, misses: 0, evictions: 0, ...extra });
const withPolicy = (p: Partial<Core['EdgePolicy']>): Core['EdgePolicy'] => ({ ...fx.edgePolicy, ...p });

async function purgeOnce(user = userEvent) {
  await user.click(screen.getByRole('button', { name: 'Purge hot cache' }));
  await user.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
}

describe('the cache panel under odd input', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });
  afterEach(() => vi.restoreAllMocks());

  it('never prints NaN or Infinity with zero limits, zero use or zero traffic', () => {
    const policy = withPolicy({ hot: { max_bytes: 0 }, cold: { max_bytes: 0 }, services: { video: { mode: 'serve' } } });
    const services = [hot('video', 0), hot('video', 5, { tier: 'cold' }), hot('music', 0, { hits: 0, misses: 0 })];
    const { container } = render(<Cache edge={edgeWith({ services })} policy={policy} onRefresh={noop} onPurged={noop} />);
    expect(container.textContent).not.toMatch(/NaN|Infinity|undefined/);
    expect(container.textContent).toContain('none allowed');
    expect(within(screen.getByRole('row', { name: /^video cold/ })).getByText('over')).toBeTruthy();
    for (const m of screen.getAllByRole('meter') as HTMLMeterElement[]) expect(m.value).toBeLessThanOrEqual(m.max);
  });

  it('clamps the bar when use is over the limit and says so', () => {
    const policy = withPolicy({ hot: { max_bytes: 10 * GiB }, services: {} });
    render(<Cache edge={edgeWith({ services: [hot('music', 30 * GiB)] })} policy={policy} onRefresh={noop} onPurged={noop} />);
    const m = screen.getByRole('meter', { name: 'music hot use' }) as HTMLMeterElement;
    expect([m.value, m.max]).toEqual([10 * GiB, 10 * GiB]);
    expect(within(screen.getByRole('row', { name: /^music hot/ })).getByText('over')).toBeTruthy();
  });

  it('copes with a policy that has no entry for a reported service, and a report with no services', () => {
    const policy = withPolicy({ services: {} });
    const { container, rerender } = render(<Cache edge={edgeWith({ services: [hot('podcasts', GiB)] })} policy={policy} onRefresh={noop} onPurged={noop} />);
    expect((screen.getByRole('meter', { name: 'podcasts hot use' }) as HTMLMeterElement).max).toBe(500 * GiB);
    rerender(<Cache edge={edgeWith({ services: [] })} policy={policy} onRefresh={noop} onPurged={noop} />);
    expect(container.textContent).toContain('The edge holds nothing yet.');
  });

  it('cuts a 10 000 character error and shows markup as text', () => {
    const huge = '<script>alert(1)</script>'.repeat(400);
    const { container } = render(<Cache edge={edgeWith({ errors: [{ at: 5, code: huge }] })} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    expect(huge.length).toBeGreaterThan(9000);
    expect(container.querySelector('script')).toBeNull();
    expect(within(screen.getByRole('list')).getByRole('listitem').textContent!.length).toBeLessThan(ERROR_MAX + 60);
  });

  it('writes nothing to the console from a report or a failed purge', async () => {
    const spies = (['log', 'info', 'warn', 'error', 'debug'] as const).map((k) => vi.spyOn(console, k).mockImplementation(noop));
    mockApi({ [`POST ${purgeRoute}`]: { status: 500, body: { code: 'internal', status: 500 } } });
    render(<Cache edge={edgeWith({ errors: [{ at: 1, code: 'secret-token-abc' }], services: [hot('video', 1)] })} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    await purgeOnce();
    await screen.findByRole('alert', { hidden: true });
    for (const s of spies) expect(s).not.toHaveBeenCalled();
  });
});

describe('purge failures and repeats', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  it('keeps the session on a 5xx and a 4xx, shows the error, and never shows pending', async () => {
    for (const status of [500, 503, 409, 403]) {
      mockApi({ [`POST ${purgeRoute}`]: { status, body: { code: 'nope', status } } });
      const onPurged = vi.fn();
      const { unmount } = render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={noop} onPurged={onPurged} />);
      await purgeOnce();
      await screen.findByRole('alert', { hidden: true });
      expect(screen.queryByText('purge pending')).toBeNull();
      expect(onPurged).not.toHaveBeenCalled();
      expect(getSession().status).toBe('signed-in');
      unmount();
    }
  });

  it('sends one purge for a double-click on the confirm button', async () => {
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    const m = mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
    const base = globalThis.fetch;
    // Hold the purge in flight so the second click lands while it is busy.
    globalThis.fetch = (async (input: Request, init?: RequestInit) => {
      if (input instanceof Request && input.method === 'POST') await gate;
      return base(input, init);
    }) as typeof fetch;
    render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    await userEvent.dblClick(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    release();
    await screen.findByText('purge pending');
    expect(m.find('POST', purgeRoute)).toHaveLength(1);
  });

  it('counts a purge as applied only by a revision after the newest known, even when the policy is ahead of the edge row', async () => {
    mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
    // The policy read is at 6 while the edge row still says 4: the purge made 7.
    const edge = edgeWith({}, { policy_revision: 4, applied_revision: 4 });
    const policy = withPolicy({ revision: 6 });
    const { rerender } = render(<Cache edge={edge} policy={policy} onRefresh={noop} onPurged={noop} />);
    await purgeOnce();
    await screen.findByText('purge pending');
    for (const applied of [5, 6]) {
      rerender(<Cache edge={{ ...edge, policy_revision: 7, applied_revision: applied }} policy={policy} onRefresh={noop} onPurged={noop} />);
      expect(screen.getByText('purge pending')).toBeTruthy();
    }
    rerender(<Cache edge={{ ...edge, policy_revision: 7, applied_revision: 7 }} policy={policy} onRefresh={noop} onPurged={noop} />);
    expect(screen.queryByText('purge pending')).toBeNull();
  });

  it('does not take another admin\'s later save for the purge: it waits for the revision read after the purge', async () => {
    const policyRoute = `/core/v1/admin/edges/${fx.edge.id}/policy`;
    // Page knew revision 4; another admin saved 5; the purge made 6.
    mockApi({ [`POST ${purgeRoute}`]: { status: 202 }, [`GET ${policyRoute}`]: { body: withPolicy({ revision: 6 }) } });
    const edge = edgeWith({}, { policy_revision: 4, applied_revision: 4 });
    const { rerender } = render(<Cache edge={edge} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    await purgeOnce();
    await screen.findByText('purge pending');
    rerender(<Cache edge={{ ...edge, policy_revision: 6, applied_revision: 5 }} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    expect(screen.getByText('purge pending')).toBeTruthy();
    rerender(<Cache edge={{ ...edge, policy_revision: 6, applied_revision: 6 }} policy={fx.edgePolicy} onRefresh={noop} onPurged={noop} />);
    expect(screen.queryByText('purge pending')).toBeNull();
  });

  it('is pending while the edge has applied nothing at all', async () => {
    mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
    const edge = edgeWith({}, { applied_revision: null, policy_revision: 0 });
    render(<Cache edge={edge} policy={undefined} onRefresh={noop} onPurged={noop} />);
    await purgeOnce();
    expect(await screen.findByText('purge pending')).toBeTruthy();
  });

  it('stops polling when the panel unmounts while a purge is pending', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
      const onRefresh = vi.fn();
      const { unmount } = render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={noop} />);
      await purgeOnce(user as unknown as typeof userEvent);
      await screen.findByText('purge pending');
      act(() => void vi.advanceTimersByTime(PURGE_POLL_MS));
      expect(onRefresh).toHaveBeenCalledTimes(1);
      unmount();
      onRefresh.mockClear();
      act(() => void vi.advanceTimersByTime(PURGE_POLL_MS * 5));
      expect(onRefresh).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });
});
