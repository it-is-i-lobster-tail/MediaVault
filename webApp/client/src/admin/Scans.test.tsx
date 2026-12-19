import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it } from 'vitest';
import { configureSession, type Video } from '../api/client';
import * as fx from '../test/fixtures';
import { mockApi, signedIn, type Call } from '../test/mockApi';
import { Libraries } from './Libraries';
import { ScanReport } from './Scans';

/** Three pages of `size` rows behind cursors "p2" and "p3", as the server pages them. */
function threePages<T>(size: number, row: (n: number) => T) {
  return (c: Call) => {
    const at = { p2: 1, p3: 2 }[c.query.get('cursor') ?? ''] ?? 0;
    const items = Array.from({ length: at === 2 ? 3 : size }, (_, i) => row(at * size + i + 1));
    return { body: { items, next_cursor: at === 2 ? null : `p${at + 2}` } };
  };
}

const scan = (n: number): Video['Scan'] => ({
  id: `scan-${n}`,
  library_id: fx.films.id,
  state: 'done',
  trigger: 'manual',
  files_seen: n,
  files_added: 0,
  files_changed: 0,
  files_removed: 0,
  items_added: 0,
  items_removed: 0,
  created_at: fx.films.created_at,
});
const entry = (n: number): Video['ScanEntry'] => ({ id: n, severity: 'warning', code: 'unmatched', rel_path: `films:file-${n}.mkv`, message: `entry ${n}` });

const rows = (caption: string) => within(screen.getByRole('table', { name: caption })).getAllByRole('row').length - 1;

describe('scans', () => {
  beforeEach(() => {
    configureSession('admin');
    signedIn();
  });

  it('distinguishes same-named libraries by owner in the scan list', async () => {
    const other = { ...fx.filmsLibrary, id: fx.recordsLibrary.id, owner: fx.viewerRef };
    mockApi({
      'GET /core/v1/libraries': { body: { items: [fx.filmsLibrary, other], next_cursor: null } },
      'GET /api/v1/admin/scans': { body: { items: [scan(1), { ...scan(2), library_id: other.id }], next_cursor: null } },
    });
    render(<Libraries />);
    const table = within(await screen.findByRole('table', { name: 'Recent scans' }));
    for (const [n, owner] of [[1, fx.adminUser], [2, fx.viewerUser]] as const) {
      const row = (await table.findByText(`Films (owner: ${owner.display_name})`)).closest('tr')!;
      expect(within(row).getByText(`${n} seen, 0 added, 0 removed`)).toBeTruthy();
    }
  });

  it('reaches video scans beyond the first 50 with Load more', async () => {
    const m = mockApi({ 'GET /api/v1/admin/scans': threePages(50, scan) });
    render(<Libraries />);
    await screen.findByText('50 seen, 0 added, 0 removed');
    const section = screen.getByRole('region', { name: 'Recent video scans' });
    expect(rows('Recent scans')).toBe(50);
    await userEvent.click(within(section).getByRole('button', { name: 'Load more' }));
    await screen.findByText('100 seen, 0 added, 0 removed');
    await userEvent.click(within(section).getByRole('button', { name: 'Load more' }));
    await screen.findByText('103 seen, 0 added, 0 removed');
    expect(rows('Recent scans')).toBe(103);
    expect(within(section).queryByRole('button', { name: 'Load more' })).toBeNull();
    expect(m.find('GET', '/api/v1/admin/scans').map((c) => c.query.get('cursor'))).toEqual([null, 'p2', 'p3']);
  });

  it('reaches scan entries beyond the first 200 with Load more', async () => {
    const m = mockApi({
      'GET /api/v1/admin/scans/scan-1': { body: scan(1) },
      'GET /api/v1/admin/scans/scan-1/entries': threePages(200, entry),
    });
    render(<ScanReport id="scan-1" />);
    await screen.findByText('entry 200');
    expect(screen.queryByText('entry 201')).toBeNull();
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('entry 400');
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }));
    await screen.findByText('entry 403');
    expect(rows('Scan entries')).toBe(403);
    expect(screen.queryByRole('button', { name: 'Load more' })).toBeNull();
    // A new filter starts again from the first page.
    await userEvent.selectOptions(screen.getByLabelText('Show'), 'error');
    const last = m.find('GET', '/api/v1/admin/scans/scan-1/entries').pop()!;
    expect(last.query.get('severity')).toBe('error');
    expect(last.query.get('cursor')).toBeNull();
    // Four hundred rows rendered three times: slow on a busy machine.
  }, 30_000);
});
