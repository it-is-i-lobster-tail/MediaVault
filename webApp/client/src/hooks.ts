import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { ApiError } from './api/client';

export interface Load<T> {
  data: T | undefined;
  error: ApiError | Error | undefined;
  loading: boolean;
  /** The route answered 404 not_found: planned and not on this server. */
  notAvailable: boolean;
  reload: () => void;
}

/** Runs an API call on mount (and when deps change or reload is called). */
export function useLoad<T>(fn: () => Promise<T>, deps: unknown[] = []): Load<T> {
  const key = JSON.stringify(deps);
  const [tick, setTick] = useState(0);
  const [result, setResult] = useState<{ key: string; tick: number; data?: T; error?: ApiError | Error }>();
  const fnRef = useRef(fn);
  useLayoutEffect(() => {
    fnRef.current = fn;
  });
  useEffect(() => {
    let live = true;
    fnRef.current().then(
      (data) => live && setResult({ key, tick, data, error: undefined }),
      (e: unknown) => live && setResult((r) => ({ key, tick, data: r?.key === key ? r.data : undefined, error: e instanceof Error ? e : new Error(String(e)) })),
    );
    return () => {
      live = false;
    };
  }, [key, tick]);
  const reload = useCallback(() => setTick((t) => t + 1), []);
  // Keep showing the previous data while a reload is in flight.
  const settled = result?.key === key && result.tick === tick;
  const error = settled ? result?.error : undefined;
  return { data: result?.data, error, loading: !settled, reload, notAvailable: error instanceof ApiError && error.notAvailable };
}

/** One page of a cursor-paged list as the APIs answer it ('' or null: the last page). */
export interface CursorPage {
  next_cursor?: string | null;
}

/** A cursor-paged list read a page at a time. */
export interface Paged<T, R = unknown> {
  /** Every item loaded so far; undefined until the first page arrives. */
  items: T[] | undefined;
  /** The first page as answered, for figures that come with the list. */
  first: R | undefined;
  error: ApiError | Error | undefined;
  /** The first page is in flight (after mount, a deps change or reload). */
  loading: boolean;
  loadingMore: boolean;
  hasMore: boolean;
  loadMore: () => void;
  /** Starts again from the first page. */
  reload: () => void;
  /** The route answered 404 not_found: planned and not on this server. */
  notAvailable: boolean;
}

interface PagedState<T, R> {
  key: string;
  tick: number;
  first?: R;
  items?: T[];
  next?: string;
  error?: Error;
  more: boolean;
}

const asError = (e: unknown) => (e instanceof Error ? e : new Error(String(e)));

/**
 * Reads a cursor-paged list: the first page on mount (and when deps change
 * or reload is called), the next one on loadMore. `items` picks the list
 * out of a page, since the APIs name it differently.
 */
export function usePaged<R extends CursorPage, T>(fetchPage: (cursor: string | undefined) => Promise<R>, items: (page: R) => T[], deps: unknown[] = []): Paged<T, R> {
  const key = JSON.stringify(deps);
  const [tick, setTick] = useState(0);
  const [state, setState] = useState<PagedState<T, R>>();
  const fns = useRef({ fetchPage, items });
  useLayoutEffect(() => {
    fns.current = { fetchPage, items };
  });
  // Answers to an older request (before a reload or a deps change) are dropped.
  const generation = useRef(0);
  // Set at once, so a second call in the same tick reads no page twice.
  const fetchingMore = useRef(false);
  useEffect(() => {
    const g = ++generation.current;
    fetchingMore.current = false;
    fns.current.fetchPage(undefined).then(
      (r) => g === generation.current && setState({ key, tick, first: r, items: fns.current.items(r), next: r.next_cursor || undefined, more: false }),
      (e: unknown) => g === generation.current && setState((p) => ({ ...(p?.key === key ? p : {}), key, tick, error: asError(e), more: false })),
    );
  }, [key, tick]);
  const reload = useCallback(() => setTick((t) => t + 1), []);
  const settled = state?.key === key && state.tick === tick;
  const next = settled ? state.next : undefined;
  const busy = settled && state.more;
  const loadMore = useCallback(() => {
    if (!next || busy || fetchingMore.current) return;
    fetchingMore.current = true;
    const g = generation.current;
    const done = (update: (p: PagedState<T, R>) => PagedState<T, R>) => {
      if (g !== generation.current) return;
      fetchingMore.current = false;
      setState((p) => p && update(p));
    };
    setState((p) => p && { ...p, more: true, error: undefined });
    fns.current.fetchPage(next).then(
      (r) => done((p) => ({ ...p, items: [...(p.items ?? []), ...fns.current.items(r)], next: r.next_cursor || undefined, more: false })),
      (e: unknown) => done((p) => ({ ...p, error: asError(e), more: false })),
    );
  }, [next, busy]);
  const error = settled ? state.error : undefined;
  // Rows of another scope (an earlier search, filter or parent) are never
  // shown; a reload of the same scope keeps its rows until the answer.
  const sameScope = state?.key === key;
  return {
    items: sameScope ? state.items : undefined,
    first: sameScope ? state.first : undefined,
    error,
    loading: !settled,
    loadingMore: busy,
    hasMore: next !== undefined,
    loadMore,
    reload,
    notAvailable: error instanceof ApiError && error.notAvailable,
  };
}

/** Wraps an action: busy flag and error capture. run() resolves to undefined when the call failed. */
export function useAction<A extends unknown[], R>(fn: (...args: A) => Promise<R>) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ApiError | Error>();
  const run = useCallback(
    async (...args: A): Promise<R | undefined> => {
      setBusy(true);
      setError(undefined);
      try {
        return await fn(...args);
      } catch (e) {
        setError(e instanceof Error ? e : new Error(String(e)));
        return undefined;
      } finally {
        setBusy(false);
      }
    },
    [fn],
  );
  return { run, busy, error, clearError: () => setError(undefined) };
}

/** Current time in seconds, updated every second (for countdowns). */
export function useNow(intervalMs = 1000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), intervalMs);
    return () => clearInterval(id);
  }, [intervalMs]);
  return Math.floor(now / 1000);
}
