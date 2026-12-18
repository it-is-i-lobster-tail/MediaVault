import { describe, expect, it, vi } from 'vitest';

// Two tabs are two copies of the client module sharing one browser (and
// one navigator.locks, the stand-in from the test setup).
async function tab() {
  vi.resetModules();
  return import('./client');
}

describe('refreshes across tabs', () => {
  it('take turns: the second is sent only after the first answer was read', async () => {
    const events: string[] = [];
    let n = 0;
    globalThis.fetch = (async () => {
      const id = ++n;
      events.push(`send ${id}`);
      await new Promise((r) => setTimeout(r, 30));
      return {
        ok: true,
        status: 200,
        json: async () => {
          events.push(`read ${id}`);
          return { access_expires_at: 2, server_time: 1 };
        },
      } as unknown as Response;
    }) as typeof fetch;
    const [a, b] = [await tab(), await tab()];
    const [ra, rb] = await Promise.all([a.refreshSession('ahead'), b.refreshSession('ahead')]);
    expect([ra, rb]).toEqual(['ok', 'ok']);
    expect(events).toEqual(['send 1', 'read 1', 'send 2', 'read 2']);
  });

  it('let the next tab go after a refresh that failed', async () => {
    let n = 0;
    globalThis.fetch = (async () => {
      if (++n === 1) throw new TypeError('Failed to fetch');
      return new Response('{}', { status: 200 });
    }) as typeof fetch;
    const [a, b] = [await tab(), await tab()];
    expect(await Promise.all([a.refreshSession('ahead'), b.refreshSession('ahead')])).toEqual(['failed', 'ok']);
  });

  it('after a 401, the tab that waited sends no refresh of its own once the other tab renewed the cookies', async () => {
    let renewed = false;
    const sent: string[] = [];
    globalThis.fetch = (async (req: Request) => {
      const path = new URL(req.url).pathname;
      sent.push(path);
      await new Promise((r) => setTimeout(r, 20));
      if (path === '/core/v1/auth/refresh') {
        renewed = true;
        return new Response('{}', { status: 200 });
      }
      return new Response('{}', { status: renewed ? 200 : 401 });
    }) as typeof fetch;
    const [a, b] = [await tab(), await tab()];
    expect(await Promise.all([a.refreshSession('expired'), b.refreshSession('expired')])).toEqual(['ok', 'ok']);
    expect(sent).toEqual(['/core/v1/me', '/core/v1/auth/refresh', '/core/v1/me']);
  });
});
