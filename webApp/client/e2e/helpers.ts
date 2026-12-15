import { expect, type Page } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

export const out = process.env.NEPTONE_DEV_OUT ?? join(import.meta.dirname, '..', '.e2e', 'stack');
export const project = process.env.NEPTONE_COMPOSE_PROJECT ?? 'neptone-console-e2e';
export const consolePort = process.env.NEPTONE_CONSOLE_PORT ?? '28445';
export const origin = `https://localhost:${consolePort}`;

/** The bootstrap secret console-prep exported for the host. */
export function secret(): string {
  return readFileSync(join(out, 'console', 'bootstrap-secret'), 'utf8').trim();
}

/** The console container's log lines (JSON), optionally since an RFC 3339 time. */
export function consoleLog(since?: string): Record<string, unknown>[] {
  const args = ['logs', ...(since ? ['--since', since] : []), `${project}-console-1`];
  const text = execFileSync('docker', args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'], maxBuffer: 64 << 20 });
  const lines: Record<string, unknown>[] = [];
  for (const l of text.split('\n')) {
    if (!l.startsWith('{')) continue;
    try {
      lines.push(JSON.parse(l) as Record<string, unknown>);
    } catch {
      /* not JSON */
    }
  }
  return lines;
}

/** Runs the host neptone-pki built by dev-stack.sh. */
export function neptonePki(args: string[]): string {
  return execFileSync(join(out, 'neptone-pki'), args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });
}

export async function signIn(page: Page): Promise<void> {
  await page.goto('/');
  await page.getByLabel('Bootstrap secret').fill(secret());
  await page.getByRole('button', { name: 'Sign in' }).click();
  await expect(page.getByRole('heading', { level: 1, name: 'Dashboard' })).toBeVisible();
}

export async function go(page: Page, label: string): Promise<void> {
  await page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: label }).click();
  await expect(page.getByRole('heading', { level: 1, name: label })).toBeVisible();
}

export const unique = (prefix: string) => `${prefix}-${Date.now().toString(36)}`;
