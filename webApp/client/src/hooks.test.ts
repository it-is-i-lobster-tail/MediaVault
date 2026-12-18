import { act, renderHook, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { usePaged } from './hooks';

type Page = { items: number[]; next_cursor: string | null };
const pages: Record<string, Page> = { '': { items: [1, 2], next_cursor: 'b' }, b: { items: [3, 4], next_cursor: 'c' }, c: { items: [5], next_cursor: null } };

function paged(fetchPage: (cursor?: string) => Promise<Page>, deps: unknown[] = []) {
  return renderHook(({ deps }) => usePaged(fetchPage, (p) => p.items, deps), { initialProps: { deps } });
}

describe('usePaged', () => {
  it('reads the first page, then each next page, and stops at the end', async () => {
    const fetchPage = vi.fn(async (cursor?: string) => pages[cursor ?? '']!);
    const { result } = paged(fetchPage);
    expect(result.current.loading).toBe(true);
    await waitFor(() => expect(result.current.items).toEqual([1, 2]));
    expect(result.current.first).toBe(pages['']);
    expect(result.current.hasMore).toBe(true);
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.items).toEqual([1, 2, 3, 4]));
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.items).toEqual([1, 2, 3, 4, 5]));
    expect(result.current.hasMore).toBe(false);
    act(() => result.current.loadMore());
    expect(fetchPage.mock.calls.map((c) => c[0])).toEqual([undefined, 'b', 'c']);
  });

  it('reads an empty cursor as the last page', async () => {
    const { result } = paged(async () => ({ items: [1], next_cursor: '' }));
    await waitFor(() => expect(result.current.items).toEqual([1]));
    expect(result.current.hasMore).toBe(false);
  });

  it('keeps what it has when a next page fails, and can try that page again', async () => {
    let fail = true;
    const fetchPage = vi.fn(async (cursor?: string) => {
      if (cursor === 'b' && fail) throw new Error('offline');
      return pages[cursor ?? '']!;
    });
    const { result } = paged(fetchPage);
    await waitFor(() => expect(result.current.items).toEqual([1, 2]));
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.error?.message).toBe('offline'));
    expect(result.current.items).toEqual([1, 2]);
    expect(result.current.hasMore).toBe(true);
    fail = false;
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.items).toEqual([1, 2, 3, 4]));
    expect(result.current.error).toBeUndefined();
  });

  it('reports a failed first page', async () => {
    const { result } = paged(async () => {
      throw new Error('down');
    });
    await waitFor(() => expect(result.current.error?.message).toBe('down'));
    expect(result.current.items).toBeUndefined();
    expect(result.current.loading).toBe(false);
  });

  it('starts again from the first page on reload and when deps change', async () => {
    const fetchPage = vi.fn(async (cursor?: string) => pages[cursor ?? '']!);
    const { result, rerender } = paged(fetchPage, ['a']);
    await waitFor(() => expect(result.current.items).toEqual([1, 2]));
    act(() => result.current.loadMore());
    await waitFor(() => expect(result.current.items).toEqual([1, 2, 3, 4]));
    act(() => result.current.reload());
    await waitFor(() => expect(result.current.items).toEqual([1, 2]));
    rerender({ deps: ['z'] });
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.items).toEqual([1, 2]);
    expect(fetchPage.mock.calls.map((c) => c[0])).toEqual([undefined, 'b', undefined, undefined]);
  });

  it('drops a next page that arrives after a reload', async () => {
    let release: () => void = () => {};
    const fetchPage = vi.fn((cursor?: string) => (cursor === 'b' ? new Promise<Page>((r) => (release = () => r(pages.b!))) : Promise.resolve(pages['']!)));
    const { result } = paged(fetchPage);
    await waitFor(() => expect(result.current.items).toEqual([1, 2]));
    act(() => result.current.loadMore());
    act(() => result.current.reload());
    await waitFor(() => expect(result.current.loading).toBe(false));
    await act(async () => release());
    expect(result.current.items).toEqual([1, 2]);
  });
});
