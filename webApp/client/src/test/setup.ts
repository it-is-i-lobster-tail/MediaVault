import { cleanup } from '@testing-library/react';
import { afterEach } from 'vitest';
import { configureSession, setSession } from '../api/client';

// jsdom has no Web Locks: holders of one name run one at a time, in order.
const queues = new Map<string, Promise<unknown>>();
const locks = {
  request<T>(name: string, holder: () => Promise<T>): Promise<T> {
    const turn = (queues.get(name) ?? Promise.resolve()).then(() => holder());
    queues.set(
      name,
      turn.catch(() => undefined),
    );
    return turn;
  },
};
Object.defineProperty(navigator, 'locks', { configurable: true, value: locks });

afterEach(() => {
  cleanup();
  configureSession('app');
  setSession({ status: 'unknown', user: undefined, reason: '', error: undefined });
  window.sessionStorage.clear();
  window.history.replaceState(null, '', '/');
});
