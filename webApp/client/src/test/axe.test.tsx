// axe-core over every screen in jsdom (layout-dependent rules such as
// color-contrast cannot run here; the Playwright suite covers those).
import { render, screen } from '@testing-library/react';
import axe from 'axe-core';
import { describe, expect, it } from 'vitest';
import { App, nav } from '../App';
import { setSession } from '../api/client';
import { mockApi } from './mockApi';
import * as fx from './fixtures';

async function violations(): Promise<string[]> {
  const r = await axe.run(document.body, {
    runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
    rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
  });
  return r.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(', ')}`);
}

describe('axe', () => {
  for (const item of nav) {
    it(`finds nothing on ${item.label}`, async () => {
      setSession({ status: 'signed-in', csrf: 'c', tag: 't', reason: '' });
      mockApi({ 'GET /api/admin/libraries': { body: fx.libraries }, 'GET /api/admin/podcasts/sources': { body: fx.podcastSources }, 'GET /api/admin/transcodes': { body: fx.transcodes }, 'GET /api/admin/downloads': { body: fx.downloads } });
      window.history.replaceState(null, '', item.to);
      render(<App />);
      await screen.findByRole('heading', { level: 1, name: item.label });
      await new Promise((r) => setTimeout(r, 50));
      expect(await violations()).toEqual([]);
    });
  }

  it('finds nothing on sign-in', async () => {
    setSession({ status: 'signed-out', reason: '' });
    mockApi({ 'GET /auth/session': { status: 401, body: {} } });
    render(<App />);
    await screen.findByLabelText('Bootstrap secret');
    expect(await violations()).toEqual([]);
  });
});
