import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { configureSession, type Core } from '../../api/client';
import * as fx from '../../test/fixtures';
import { mockApi, signedIn } from '../../test/mockApi';
import { parseBytes, Services, showBytes } from './Services';
import { usePolicy } from './policy';

function Shown({ onSaved }: { onSaved: () => void }) {
  return <Services edgeId={fx.edge.id} policy={usePolicy(fx.edge.id)} onSaved={onSaved} />;
}

const route = `/core/v1/admin/edges/${fx.edge.id}/policy`;
const put = (m: ReturnType<typeof mockApi>) => m.find('PUT', route);
const sent = (m: ReturnType<typeof mockApi>, i = 0) => put(m)[i]!.body as Core['EdgePolicy'];

function show(onSaved = () => {}) {
  render(<Shown onSaved={onSaved} />);
  return screen.findByRole('button', { name: 'Save services' });
}

/** A server that stores what it is sent under the next revision. */
const stores = { [`PUT ${route}`]: (c: { body: unknown }) => ({ body: { ...(c.body as Core['EdgePolicy']), revision: (c.body as Core['EdgePolicy']).revision + 1 } }) };

describe('the edge services table', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  it('reads sizes in decimal (GB, TB) and binary (GiB, TiB) units, as labelled', () => {
    expect(parseBytes('2 TB')).toBe(2e12);
    expect(parseBytes('1.5 GB')).toBe(1.5e9);
    expect(parseBytes('500 GiB')).toBe(500 * 2 ** 30);
    expect(parseBytes('1tib')).toBe(2 ** 40);
    expect(parseBytes('1024')).toBe(1024);
    for (const bad of ['', 'lots', '1 PB', '-1 GB', '1e3', '9999999999 TiB']) expect(parseBytes(bad)).toBeUndefined();
    expect(showBytes(500 * 2 ** 30)).toBe('500 GiB');
    expect(showBytes(4e12)).toBe('4 TB');
    expect(showBytes(1001)).toBe('1001 B');
  });

  it('hides what does not apply: on miss outside serve, web has only off and pass', async () => {
    mockApi();
    await show();
    expect(screen.getByLabelText('video on miss')).toBeTruthy();
    expect(screen.queryByLabelText('music on miss')).toBeNull();
    expect(screen.queryByLabelText('music artwork')).toBeNull();
    expect(screen.queryByLabelText('music hot limit')).toBeNull();
    expect(screen.queryByLabelText('audiobooks search')).toBeNull();
    expect(screen.queryByLabelText('podcasts upload')).toBeNull();
    const web = screen.getByLabelText('web mode');
    expect(within(web).getAllByRole('option').map((o) => o.textContent)).toEqual(['off', 'pass']);
    expect(screen.queryByLabelText('web search')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('video mode'), 'pass');
    expect(screen.queryByLabelText('video on miss')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('music mode'), 'serve');
    expect(screen.getByLabelText('music on miss')).toBeTruthy();
  });

  it('sends byte limits typed with units as bytes, and leaves out members a mode refuses', async () => {
    const m = mockApi(stores);
    await show();
    await userEvent.selectOptions(screen.getByLabelText('music mode'), 'serve');
    await userEvent.type(screen.getByLabelText('music hot limit'), '50 GB');
    await userEvent.clear(screen.getByLabelText('Hot cache limit'));
    await userEvent.type(screen.getByLabelText('Hot cache limit'), '1 TiB');
    await userEvent.clear(screen.getByLabelText('Cold store limit'));
    await userEvent.type(screen.getByLabelText('Cold store limit'), '8 TB');
    await userEvent.selectOptions(screen.getByLabelText('video mode'), 'pass');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('Saved as revision 5.');
    const p = sent(m);
    expect(p.hot).toEqual({ max_bytes: 2 ** 40 });
    expect(p.cold).toEqual({ max_bytes: 8e12 });
    expect(p.services.music).toEqual({ mode: 'serve', search: 'core', upload: 'pass', on_miss: 'fetch', artwork: 'placed', hot_max_bytes: 50e9 });
    // Under pass the serve-only members go; the rebuild counter stays.
    expect(p.services.video).toEqual({ mode: 'pass', search: 'edge', index: 'placed', index_seq: 2, upload: 'pass' });
    expect(p.services.audiobooks).toEqual({ mode: 'off' });
    expect(p.services.web).toEqual({ mode: 'pass' });
  });

  it('refuses a size it cannot read, next to its field, and sends nothing', async () => {
    const m = mockApi(stores);
    await show();
    await userEvent.clear(screen.getByLabelText('Hot cache limit'));
    await userEvent.type(screen.getByLabelText('Hot cache limit'), 'plenty');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    const input = screen.getByLabelText('Hot cache limit');
    expect(input.getAttribute('aria-invalid')).toBe('true');
    expect(document.getElementById(input.getAttribute('aria-describedby')!)!.textContent).toMatch(/not a size/);
    expect(put(m)).toHaveLength(0);
  });

  it('shows the index scope only when search is edge, and sends it', async () => {
    const m = mockApi(stores);
    await show();
    expect(screen.getByLabelText('video index scope')).toBeTruthy();
    expect(screen.queryByLabelText('music index scope')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('video search'), 'core');
    expect(screen.queryByLabelText('video index scope')).toBeNull();
    await userEvent.selectOptions(screen.getByLabelText('music search'), 'edge');
    await userEvent.selectOptions(screen.getByLabelText('music index scope'), 'placed');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('Saved as revision 5.');
    expect(sent(m).services.music).toEqual({ mode: 'pass', search: 'edge', index: 'placed', upload: 'pass' });
    expect(sent(m).services.video!.index).toBeUndefined();
  });

  it('sends If-Match with the loaded revision and gives placements and the purge counter back unchanged', async () => {
    const m = mockApi(stores);
    const onSaved = vi.fn();
    await show(onSaved);
    await userEvent.selectOptions(screen.getByLabelText('podcasts mode'), 'pass');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('Saved as revision 5.');
    expect(put(m)[0]!.headers.get('If-Match')).toBe('"4"');
    const p = sent(m);
    expect(p.revision).toBe(4);
    expect(p.placements).toEqual(fx.edgePolicy.placements);
    expect(p.purge_seq).toBe(fx.edgePolicy.purge_seq);
    expect(p.services.podcasts).toEqual({ mode: 'pass', search: 'core' });
    expect(onSaved).toHaveBeenCalled();
    // The next save names the stored revision.
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('Saved as revision 6.');
    expect(put(m)[1]!.headers.get('If-Match')).toBe('"5"');
  });

  it('on 412 reloads the policy, shows what changed and keeps the edits for the next save', async () => {
    const fresh: Core['EdgePolicy'] = { ...fx.edgePolicy, revision: 7, purge_seq: 4, services: { ...fx.edgePolicy.services, music: { mode: 'off' } }, placements: [] };
    let current = fx.edgePolicy;
    const m = mockApi({
      [`GET ${route}`]: () => ({ body: current }),
      [`PUT ${route}`]: (c) => {
        if (c.headers.get('If-Match') !== `"${current.revision}"`) {
          return { status: 412, body: { code: 'revision_mismatch', status: 412 } };
        }
        return { body: { ...(c.body as Core['EdgePolicy']), revision: current.revision + 1 } };
      },
    });
    await show();
    // Another admin saves meanwhile.
    current = fresh;
    await userEvent.selectOptions(screen.getByLabelText('audiobooks mode'), 'serve');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    const alert = await screen.findByText(/changed since you loaded it \(now revision 7\)/);
    const box = alert.closest('[role="alert"]') as HTMLElement;
    expect(box.textContent).toContain('services.music.mode: pass → off');
    expect(box.textContent).toContain('purge_seq: 3 → 4');
    expect(box.textContent).toContain('placements: changed (0 now)');
    // The admin's edit survives the reload.
    expect((screen.getByLabelText('audiobooks mode') as HTMLSelectElement).value).toBe('serve');
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('Saved as revision 8.');
    expect(put(m)[1]!.headers.get('If-Match')).toBe('"7"');
    expect(sent(m, 1).placements).toEqual([]);
    expect(sent(m, 1).purge_seq).toBe(4);
    expect(sent(m, 1).services.audiobooks!.mode).toBe('serve');
  });

  it('says what 428 means', async () => {
    mockApi({ [`PUT ${route}`]: { status: 428, body: { code: 'revision_required', status: 428 } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    expect(await screen.findByText(/needs the revision the change applies to/)).toBeTruthy();
  });

  it('shows each problem of a 400 next to its field', async () => {
    const detail = ['services.video.hot_max_bytes: must not exceed hot.max_bytes', 'services.music.index: applies only with search: edge', 'services.web: web takes only mode', 'placements[0].ref_id: must be a lower-case UUID'].join('\n');
    mockApi({ [`PUT ${route}`]: { status: 400, body: { code: 'invalid_request', status: 400, detail } } });
    await show();
    await userEvent.click(screen.getByRole('button', { name: 'Save services' }));
    await screen.findByText('The server refused the request as invalid.');
    const near = (label: string) => {
      const el = screen.getByLabelText(label);
      expect(el.getAttribute('aria-invalid')).toBe('true');
      return document.getElementById(el.getAttribute('aria-describedby')!)!.textContent;
    };
    expect(near('video hot limit')).toBe('must not exceed hot.max_bytes');
    expect(near('web mode')).toBe('web takes only mode');
    // A field this form does not show is listed with its name.
    expect(screen.getByText('services.music.index: applies only with search: edge')).toBeTruthy();
    expect(screen.getByText('placements[0].ref_id: must be a lower-case UUID')).toBeTruthy();
    expect(screen.getByLabelText('video mode').getAttribute('aria-invalid')).toBeNull();
  });
});
