// axe-core over every screen in jsdom (layout-dependent rules such as
// color-contrast cannot run here).
import { render, screen } from '@testing-library/react';
import axe from 'axe-core';
import { describe, expect, it } from 'vitest';
import { Console, nav as adminNav } from '../admin/Console';
import { configureSession, setSession } from '../api/client';
import { nav as siteNav, Site } from '../app/Site';
import { mockApi, signedIn } from './mockApi';

async function violations(): Promise<string[]> {
  const r = await axe.run(document.body, {
    runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
    rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
  });
  return r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`);
}

const empty = {
  'GET /v1/albums': { body: { albums: [], next_cursor: '' } },
  'GET /v1/books': { body: { books: [], next_cursor: '' } },
  'GET /v1/shows': { body: { shows: [], next_cursor: '' } },
  'GET /api/v1/libraries': { body: { items: [], next_cursor: null } },
};

describe('axe', () => {
  for (const item of adminNav) {
    it(`finds nothing on the admin page ${item.label}`, async () => {
      configureSession('admin');
      signedIn();
      mockApi();
      window.history.replaceState(null, '', item.to);
      render(<Console />);
      await screen.findByRole('heading', { level: 1, name: item.label });
      await new Promise((r) => setTimeout(r, 50));
      expect(await violations()).toEqual([]);
    });
  }

  for (const item of siteNav) {
    it(`finds nothing on the page ${item.label}`, async () => {
      signedIn();
      mockApi(empty);
      window.history.replaceState(null, '', item.to);
      render(<Site />);
      await screen.findByRole('heading', { level: 1 });
      await new Promise((r) => setTimeout(r, 50));
      expect(await violations()).toEqual([]);
    });
  }

  it('finds nothing on sign-in', async () => {
    setSession({ status: 'signed-out', reason: '' });
    mockApi({ 'GET /core/v1/me': { status: 401, body: { code: 'unauthenticated' } }, 'POST /core/v1/auth/refresh': { status: 401, body: { code: 'unauthenticated' } } });
    render(<Site />);
    await screen.findByRole('button', { name: /identity provider/i });
    expect(await violations()).toEqual([]);
  });
});
