import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Cache, ERROR_MAX, hitRate, PURGE_POLL_MS } from './Cache';
import { sizeLike } from './Services';

const GiB = 2 ** 30;
const purgeRoute = `/core/v1/admin/edges/${fx.edge.id}/purge`;

function edgeWith(status: Partial<Core['EdgeStatus']>, more: Partial<Core['Edge']> = {}): Core['Edge'] {
  return { ...fx.edge, ...more, status: { ...fx.edge.status!, ...status } };
}

const usage: Core['EdgeServiceStatus'][] = [
  { service: 'video', tier: 'hot', bytes: 50 * GiB, objects: 120, hits: 3, misses: 1, evictions: 7 },
  { service: 'video', tier: 'cold', bytes: 1e12, objects: 900, hits: 0, misses: 0, evictions: 0 },
  { service: 'music', tier: 'hot', bytes: 10 * GiB, objects: 40, hits: 0, misses: 0, evictions: 0 },
];

describe('the edge cache panel', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  it('shows bytes against the limit per service and tier, with the hit rate', () => {
    render(<Cache edge={edgeWith({ services: usage })} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    // Video has its own 100 GiB hot share; music falls back to the edge-wide 500 GiB.
    const videoHot = screen.getByRole('meter', { name: 'video hot use' }) as HTMLMeterElement;
    expect([videoHot.value, videoHot.max]).toEqual([50 * GiB, 100 * GiB]);
    const musicHot = screen.getByRole('meter', { name: 'music hot use' }) as HTMLMeterElement;
    expect(musicHot.max).toBe(500 * GiB);
    const videoCold = screen.getByRole('meter', { name: 'video cold use' }) as HTMLMeterElement;
    expect([videoCold.value, videoCold.max]).toEqual([1e12, 4e12]);
    const allHot = screen.getByRole('meter', { name: 'hot use, all services' }) as HTMLMeterElement;
    expect([allHot.value, allHot.max]).toEqual([60 * GiB, 500 * GiB]);
    const row = screen.getByRole('row', { name: /^video hot/ });
    expect(within(row).getByText('50 GiB of 100 GiB', { exact: false })).toBeTruthy();
    expect(within(row).getByText('75%')).toBeTruthy();
    expect(within(row).getByText('7')).toBeTruthy();
    expect(within(screen.getByRole('row', { name: /^music hot/ })).getByText('no traffic')).toBeTruthy();
    expect(screen.getByText(/As the edge reported it/)).toBeTruthy();
  });

  it('shows use in the unit the services form shows the limit in', () => {
    render(<Cache edge={edgeWith({ services: usage })} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    // The form shows the cold limit as "4 TB" (decimal), not 3.6 TiB.
    expect(within(screen.getByRole('row', { name: /^video cold/ })).getByText('1 TB of 4 TB', { exact: false })).toBeTruthy();
    expect(sizeLike(1.5e12, 4e12)).toBe('1.5 TB');
    expect(sizeLike(512 * 2 ** 20, 500 * 2 ** 30)).toBe('0.5 GiB');
    expect(sizeLike(53.7e9)).toBe('53.7 GB');
    expect(sizeLike(999)).toBe('999 B');
  });

  it('computes the hit rate and says when there was no traffic', () => {
    expect(hitRate(0, 0)).toBe('no traffic');
    expect(hitRate(1, 2)).toBe('33.3%');
    expect(hitRate(5, 0)).toBe('100%');
  });

  it('flags a tier over its limit', () => {
    render(<Cache edge={edgeWith({ services: [{ ...usage[0]!, bytes: 120 * GiB }] })} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    expect(within(screen.getByRole('row', { name: /^video hot/ })).getByText('over')).toBeTruthy();
  });

  it('asks before purging, sends it, and shows it pending until the edge applies a later revision', async () => {
    const m = mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
    const onRefresh = vi.fn();
    const edge = edgeWith({}, { policy_revision: 4, applied_revision: 4 });
    const { rerender } = render(<Cache edge={edge} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={onRefresh} />);
    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    expect(m.find('POST', purgeRoute)).toHaveLength(0);
    const dialog = screen.getByRole('alertdialog', { name: 'Purge the hot cache?' });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(m.find('POST', purgeRoute)).toHaveLength(0);

    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    await screen.findByText('purge pending');
    expect(m.find('POST', purgeRoute)).toHaveLength(1);
    expect(onRefresh).toHaveBeenCalled();

    // The purge made revision 5; the edge still on 4, or told of 5 but not applied it, is pending.
    rerender(<Cache edge={{ ...edge, policy_revision: 5 }} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={onRefresh} />);
    expect(screen.getByText('purge pending')).toBeTruthy();
    rerender(<Cache edge={{ ...edge, policy_revision: 5, applied_revision: 5 }} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={onRefresh} />);
    expect(screen.queryByText('purge pending')).toBeNull();
    expect(screen.getByText('The edge applied the purge.')).toBeTruthy();
  });

  it('re-reads the edge while a purge is pending, and stops once it is applied', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      mockApi({ [`POST ${purgeRoute}`]: { status: 202 } });
      const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
      const onRefresh = vi.fn();
      const { rerender } = render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={onRefresh} />);
      await user.click(screen.getByRole('button', { name: 'Purge hot cache' }));
      await user.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
      await screen.findByText('purge pending');
      onRefresh.mockClear();
      vi.advanceTimersByTime(PURGE_POLL_MS);
      expect(onRefresh).toHaveBeenCalledTimes(1);
      rerender(<Cache edge={{ ...fx.edge, applied_revision: 5 }} policy={fx.edgePolicy} onRefresh={onRefresh} onPurged={onRefresh} />);
      onRefresh.mockClear();
      vi.advanceTimersByTime(PURGE_POLL_MS * 4);
      expect(onRefresh).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it('waits for the revision the purge made, even when another admin saved after this page read the policy', async () => {
    // The page read revision 4; another admin saved 5; the purge made 6.
    const m = mockApi({ [`POST ${purgeRoute}`]: { status: 202 }, [`GET /core/v1/admin/edges/${fx.edge.id}/policy`]: { body: { ...fx.edgePolicy, revision: 6 } } });
    const edge = edgeWith({}, { policy_revision: 4, applied_revision: 4 });
    const { rerender } = render(<Cache edge={edge} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    await screen.findByText('purge pending');
    expect(m.find('GET', `/core/v1/admin/edges/${fx.edge.id}/policy`)).toHaveLength(1);
    rerender(<Cache edge={{ ...edge, policy_revision: 6, applied_revision: 5 }} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    expect(screen.getByText('purge pending')).toBeTruthy();
    rerender(<Cache edge={{ ...edge, policy_revision: 6, applied_revision: 6 }} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    expect(screen.getByText('The edge applied the purge.')).toBeTruthy();
  });

  it('still shows the purge pending when the policy cannot be read after it', async () => {
    mockApi({ [`POST ${purgeRoute}`]: { status: 202 }, [`GET /core/v1/admin/edges/${fx.edge.id}/policy`]: { status: 500, body: { code: 'internal', status: 500 } } });
    render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    expect(await screen.findByText('purge pending')).toBeTruthy();
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });

  it('shows a refused purge and nothing pending', async () => {
    mockApi({ [`POST ${purgeRoute}`]: { status: 404, body: { code: 'not_found', status: 404 } } });
    render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    await userEvent.click(screen.getByRole('button', { name: 'Purge hot cache' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Purge' }));
    // Inside the dialog, which stays open, not behind it.
    expect(await within(screen.getByRole('alertdialog')).findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('purge pending')).toBeNull();
  });

  it('lists the last errors newest first, as text, cut when long', () => {
    const html = '<img src=x onerror="alert(1)"><b>bold</b>';
    const long = 'x'.repeat(ERROR_MAX * 3);
    const errors = [
      { at: 1000, code: 'oldest' },
      { at: 3000, code: html },
      { at: 2000, code: long },
    ];
    const { container } = render(<Cache edge={edgeWith({ errors })} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    const items = within(screen.getByRole('list')).getAllByRole('listitem');
    expect(items).toHaveLength(3);
    expect(items[0]!.textContent).toContain(html);
    expect(items[2]!.textContent).toContain('oldest');
    expect(container.querySelector('img, b')).toBeNull();
    const shown = items[1]!.querySelector('code')!.textContent!;
    expect(shown.length).toBe(ERROR_MAX);
    expect(shown.endsWith('…')).toBe(true);
  });

  it('says so when there are no errors and the edge holds nothing', () => {
    render(<Cache edge={fx.edge} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    expect(screen.getByText('No errors reported.')).toBeTruthy();
    expect(screen.getByText('The edge holds nothing yet.')).toBeTruthy();
  });

  it('shows the use without a bar while the policy is not loaded', () => {
    render(<Cache edge={edgeWith({ services: usage })} policy={undefined} onRefresh={() => {}} onPurged={() => {}} />);
    expect(screen.queryByRole('meter')).toBeNull();
    expect(within(screen.getByRole('row', { name: /^video hot/ })).getByText('53.7 GB')).toBeTruthy();
  });

  it('has no axe violations with use and errors shown', async () => {
    render(<Cache edge={edgeWith({ services: usage, errors: [{ at: 1, code: 'fetch_failed' }] })} policy={fx.edgePolicy} onRefresh={() => {}} onPurged={() => {}} />);
    const r = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  });
});
