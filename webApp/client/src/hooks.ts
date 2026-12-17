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
