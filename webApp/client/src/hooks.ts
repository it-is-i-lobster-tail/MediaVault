import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { api, ApiError, unwrap } from './api/client';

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

/** The console's own account and device at the API (GET /me). */
export interface Self {
  account: string;
  device: string;
}

let selfCache: Promise<Self> | undefined;

/** Forgets the cached identity (sign-out, tests). */
export function resetSelf(): void {
  selfCache = undefined;
}

function loadSelf(): Promise<Self> {
  if (!selfCache) {
    const p = api.GET('/me').then((r) => {
      const me = unwrap(r);
      return { account: me.account.id, device: me.device.id };
    });
    selfCache = p;
    p.catch(() => {
      if (selfCache === p) selfCache = undefined; // retried on next use
    });
  }
  return selfCache;
}

/**
 * The console's own identity, used to hide actions that would lock the
 * console out (the relay and the API refuse them too). Undefined until known.
 */
export function useSelf(): Self | undefined {
  return useLoad(loadSelf).data;
}
