import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { Search, searchAt } from './Search';

const base = `/core/v1/admin/edges/${fx.edge.id}/search`;

const policy: Core['EdgePolicy'] = {
  ...fx.edgePolicy,
  services: {
    video: { mode: 'serve', search: 'edge', index: 'placed', index_seq: 2 },
    music: { mode: 'serve', search: 'edge' },
    audiobooks: { mode: 'pass', search: 'off' },
    podcasts: { mode: 'off' },
    web: { mode: 'pass' },
  },
};

function edgeWith(indexes: Core['EdgeIndexStatus'][]): Core['Edge'] {
  return { ...fx.edge, status: { ...fx.edge.status!, indexes } };
}

const indexes: Core['EdgeIndexStatus'][] = [
  { index: 'video', state: 'ready', documents: 1500, applied_seq: 90, lag: 0, queries: 3 },
  { index: 'music', state: 'ready', documents: 4321, applied_seq: 88, lag: 12, queries: 0 },
];

const row = (svc: string) => screen.getByRole('row', { name: new RegExp(`^${svc}`) });

describe('the edge search panel', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  it('shows scope, documents, sequences, lag and queries per service on the edge', () => {
    render(<Search edge={edgeWith(indexes)} policy={policy} onChanged={() => {}} />);
    const video = within(row('video'));
    expect(video.getByText('placed')).toBeTruthy();
    expect(video.getByText('1,500')).toBeTruthy();
    expect(video.getAllByText('90')).toHaveLength(2);
    expect(video.getByText('current')).toBeTruthy();
    expect(video.getByText('3')).toBeTruthy();
    const music = within(row('music'));
    expect(music.getByText('all')).toBeTruthy();
    expect(music.getByText('88')).toBeTruthy();
    expect(music.getByText('100')).toBeTruthy();
    expect(music.getByText('12 behind')).toBeTruthy();
    expect(music.queryByText('current')).toBeNull();
  });

  it('shows a service with search at the core or off with no index and no actions', () => {
    // An edge still reporting an index for a service moved off the edge shows none of it.
    render(<Search edge={edgeWith([...indexes, { index: 'audiobooks', state: 'ready', documents: 7, applied_seq: 5, lag: 0, queries: 1 }])} policy={policy} onChanged={() => {}} />);
    for (const [svc, text] of [
      ['audiobooks', 'off through the edge'],
      ['podcasts', 'off through the edge'],
    ] as const) {
      const r = within(row(svc));
      expect(r.getByText(text)).toBeTruthy();
      expect(r.queryByRole('button')).toBeNull();
      expect(r.queryByText('7')).toBeNull();
    }
    render(<Search edge={fx.edge} policy={{ ...policy, services: { music: { mode: 'pass' } } }} onChanged={() => {}} />);
    expect(screen.getAllByText('at the core: searches pass through to it')).toHaveLength(1);
    expect(searchAt(policy, 'podcasts')).toBe('off');
    expect(searchAt({ ...policy, services: {} }, 'video')).toBe('off');
    expect(searchAt(policy, 'audiobooks')).toBe('off');
    expect(searchAt({ ...policy, services: { video: { mode: 'serve' } } }, 'video')).toBe('core');
  });

  it('shows each index state and when the served index was built', () => {
    const builtAt = Date.now() - 2 * 3600 * 1000;
    render(
      <Search
        edge={edgeWith([
          { index: 'video', state: 'ready', built_at: builtAt, documents: 1, applied_seq: 1, lag: 0, queries: 0 },
          { index: 'music', state: 'failed', built_at: null, documents: 0, applied_seq: 0, lag: 0, queries: 0 },
        ])}
        policy={policy}
        onChanged={() => {}}
      />,
    );
    const video = within(row('video'));
    expect(video.getByText('ready')).toBeTruthy();
    expect(video.getByText('built 2 h ago')).toBeTruthy();
    const music = within(row('music'));
    expect(music.getByText('failed').className).toContain('badge-bad');
    expect(music.getByText('no index served yet')).toBeTruthy();
  });

  it('shows a stored edge search under pass at the core, as pass keeps nothing on the edge', () => {
    const stale: Core['EdgePolicy'] = { ...policy, services: { ...policy.services, music: { mode: 'pass', search: 'edge', index: 'placed' } } };
    expect(searchAt(stale, 'music')).toBe('core');
    expect(searchAt(policy, 'music')).toBe('edge');
    render(<Search edge={edgeWith(indexes)} policy={stale} onChanged={() => {}} />);
    const r = within(row('music'));
    expect(r.getByText('at the core: searches pass through to it')).toBeTruthy();
    expect(r.queryByRole('button')).toBeNull();
    expect(r.queryByText('4,321')).toBeNull();
  });

  it('says so when the edge has not reported an index yet', () => {
    render(<Search edge={edgeWith([])} policy={policy} onChanged={() => {}} />);
    expect(within(row('video')).getByText('not reported yet')).toBeTruthy();
    expect(within(row('video')).getByRole('button', { name: 'Rebuild video index' })).toBeTruthy();
  });

  it('asks before rebuilding, sends it, and shows the next status', async () => {
    const m = mockApi({ [`POST ${base}/music/rebuild`]: { status: 202 } });
    const onChanged = vi.fn();
    const { rerender } = render(<Search edge={edgeWith(indexes)} policy={policy} onChanged={onChanged} />);
    await userEvent.click(screen.getByRole('button', { name: 'Rebuild music index' }));
    await userEvent.click(within(screen.getByRole('alertdialog', { name: 'Rebuild the music index?' })).getByRole('button', { name: 'Cancel' }));
    expect(m.find('POST', `${base}/music/rebuild`)).toHaveLength(0);

    await userEvent.click(screen.getByRole('button', { name: 'Rebuild music index' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Rebuild' }));
    await vi.waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
    expect(m.find('POST', `${base}/music/rebuild`)).toHaveLength(1);
    expect(screen.queryByRole('alertdialog')).toBeNull();

    rerender(<Search edge={edgeWith([indexes[0]!, { index: 'music', state: 'ready', documents: 4400, applied_seq: 100, lag: 0, queries: 0 }])} policy={policy} onChanged={onChanged} />);
    expect(within(row('music')).getByText('4,400')).toBeTruthy();
    expect(within(row('music')).getByText('current')).toBeTruthy();
  });

  it('asks before dropping, sends it, and shows the search at the core from the next policy', async () => {
    const m = mockApi({ [`DELETE ${base}/video`]: { status: 204 } });
    const onChanged = vi.fn();
    const { rerender } = render(<Search edge={edgeWith(indexes)} policy={policy} onChanged={onChanged} />);
    await userEvent.click(screen.getByRole('button', { name: 'Drop video index' }));
    expect(m.find('DELETE', `${base}/video`)).toHaveLength(0);
    await userEvent.click(within(screen.getByRole('alertdialog', { name: 'Drop the video index?' })).getByRole('button', { name: 'Drop' }));
    await vi.waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
    expect(m.find('DELETE', `${base}/video`)).toHaveLength(1);

    rerender(<Search edge={edgeWith(indexes)} policy={{ ...policy, services: { ...policy.services, video: { mode: 'serve', search: 'core' } } }} onChanged={onChanged} />);
    expect(within(row('video')).getByText('at the core: searches pass through to it')).toBeTruthy();
    expect(within(row('video')).queryByRole('button')).toBeNull();
  });

  it('shows a refusal inside the dialog, and not in the next one', async () => {
    mockApi({ [`POST ${base}/video/rebuild`]: { status: 409, body: { code: 'conflict', status: 409 } } });
    const onChanged = vi.fn();
    render(<Search edge={edgeWith(indexes)} policy={policy} onChanged={onChanged} />);
    await userEvent.click(screen.getByRole('button', { name: 'Rebuild video index' }));
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Rebuild' }));
    expect(await within(screen.getByRole('alertdialog')).findByRole('alert')).toBeTruthy();
    expect(onChanged).not.toHaveBeenCalled();
    await userEvent.click(within(screen.getByRole('alertdialog')).getByRole('button', { name: 'Cancel' }));
    await userEvent.click(screen.getByRole('button', { name: 'Rebuild music index' }));
    expect(within(screen.getByRole('alertdialog')).queryByRole('alert')).toBeNull();
  });

  it('has no axe violations', async () => {
    render(<Search edge={edgeWith(indexes)} policy={policy} onChanged={() => {}} />);
    const r = await axe.run(document.body, { rules: { 'color-contrast': { enabled: false }, region: { enabled: false } } });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  });
});
