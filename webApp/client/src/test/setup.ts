import { cleanup } from '@testing-library/react';
import { afterEach } from 'vitest';
import { configureSession, setSession } from '../api/client';

afterEach(() => {
  cleanup();
  configureSession('app');
  setSession({ status: 'unknown', user: undefined, reason: '', error: undefined });
  window.sessionStorage.clear();
  window.history.replaceState(null, '', '/');
});
