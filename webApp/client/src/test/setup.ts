import { cleanup } from '@testing-library/react';
import { afterEach } from 'vitest';
import { resetSelf } from '../hooks';

afterEach(() => {
  cleanup();
  resetSelf();
  window.history.replaceState(null, '', '/');
});
