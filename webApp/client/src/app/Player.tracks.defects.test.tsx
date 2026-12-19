import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mockApi, type Call } from '../test/mockApi';
import { Site } from './Site';

const secret = 'tok-SECRET-token';
const title = 'Night Train Secret Title';
const sub = { forced: false, sdh: false, external: false, deliverable: true };
const audio = (stream: number, name: string, selected: boolean) => ({ stream, name, codec: 'aac', channels: 2, default: stream === 1, delivery: 'copy', selected });

type Sub = Record<string, unknown>;
function session(id: string, stream: number, resume: number, subs: Sub[] = []) {
  return {
    status: 201,
    body: {
      id,
      mode: 'direct',
      media_file_id: 'file-1',
      url: `/api/v1/play/${id}/${secret}/file`,
      resume_position_ms: resume,
      audio_tracks: [audio(1, 'English', stream === 1), audio(2, 'Commentary', stream === 2), audio(3, 'Director', stream === 3)],
      subtitle_tracks: subs,
    },
  };
}

type Create = (c: Call) => { status: number; body: unknown } | Promise<{ status: number; body: unknown }>;

async function open(create: Create) {
  cleanup();
  await new Promise((r) => setTimeout(r, 0));
  const ids = ['s1', 's2', 's3', 's4'];
  const stopRoutes = Object.fromEntries(ids.flatMap((id) => [[`DELETE /api/v1/playback/sessions/${id}`, { status: 204 }], [`POST /api/v1/playback/sessions/${id}/progress`, { status: 204 }]]));
  const m = mockApi({
    'GET /api/v1/items/film-1': {
      body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title, can_download: false, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } },
    },
    'POST /api/v1/playback/sessions': (c: Call) => create(c) as never,
    ...stopRoutes,
  });
  window.history.replaceState(null, '', '/video/items/film-1');
  const page = render(<Site />);
  await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
  return { m, page };
}

/** Every session id that was created and not stopped. */
function live(m: ReturnType<typeof mockApi>, created: string[]) {
  return created.filter((id) => m.find('DELETE', `/api/v1/playback/sessions/${id}`).length === 0);
}

const trackAttrs = () => [...document.querySelectorAll('video track')].map((t) => [t.getAttribute('srclang'), t.hasAttribute('default')]);

describe('video tracks: edge cases', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('two quick audio switches leave no session running that is not on screen', async () => {
    const created: string[] = [];
    const { m } = await open((c) => {
      const b = c.body as { audio_stream?: number };
      const id = `s${created.length + 1}`;
      created.push(id);
      return session(id, b.audio_stream ?? 1, 5000);
    });
    // The mock answers at once, so hold the two switch requests until both are sent.
    const real = globalThis.fetch;
    const gates: Array<() => void> = [];
    globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
      const req = typeof input === 'string' ? undefined : input;
      if (req && req.method === 'POST' && new URL(req.url).pathname === '/api/v1/playback/sessions' && (await req.clone().text()).includes('audio_stream')) {
        await new Promise<void>((r) => gates.push(r));
      }
      return real(input as never, init);
    }) as typeof fetch;
    const sel = screen.getByRole('combobox', { name: 'Audio' });
    fireEvent.change(sel, { target: { value: '2' } });
    fireEvent.change(sel, { target: { value: '3' } });
    await waitFor(() => expect(gates.length).toBeGreaterThan(0));
    await act(async () => gates.forEach((g) => g()));
    await new Promise((r) => setTimeout(r, 30));
    const shown = document.querySelector('video')!.getAttribute('src')!;
    const showing = created.find((id) => shown.includes(`/${id}/`))!;
    expect(live(m, created)).toEqual([showing]);
  });

  it('stops at once a session whose create comes back after the page went', async () => {
    const { m, page } = await open((c) => {
      const b = c.body as { audio_stream?: number };
      return b.audio_stream === undefined ? session('s1', 1, 0) : session('s2', b.audio_stream, 0);
    });
    // Hold the switch's create until the page has gone.
    const real = globalThis.fetch;
    let release = () => {};
    const held = new Promise<void>((r) => (release = r));
    globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
      if (typeof input !== 'string' && input.method === 'POST' && new URL(input.url).pathname === '/api/v1/playback/sessions') await held;
      return real(input as never, init);
    }) as typeof fetch;
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Commentary');
    page.unmount();
    release();
    await waitFor(() => expect(m.find('DELETE', '/api/v1/playback/sessions/s2')).toHaveLength(1));
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1);
  });

  it('a failed create goes back to Play with the error, stops the old session once with its position and never reports for it again', async () => {
    const log = vi.spyOn(console, 'error').mockImplementation(() => {});
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    const out = vi.spyOn(console, 'log').mockImplementation(() => {});
    const { m } = await open((c) => {
      const b = c.body as { audio_stream?: number };
      return b.audio_stream === undefined ? session('s1', 1, 0) : { status: 503, body: { code: 'busy', title: `busy ${secret} ${title}`, status: 503 } };
    });
    const el = document.querySelector('video')!;
    fireEvent.loadedMetadata(el);
    el.currentTime = 90.5;
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Commentary');
    expect(await screen.findByRole('button', { name: 'Play' })).toBeTruthy();
    const stops = m.find('DELETE', '/api/v1/playback/sessions/s1');
    expect(stops).toHaveLength(1);
    expect(stops[0]!.body).toEqual({ position_ms: 90_500 });
    expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')).toHaveLength(0);
    for (const spy of [log, warn, out]) expect(JSON.stringify(spy.mock.calls)).not.toContain(secret);
  });

  it('an audio switch that has not started playing (position 0) stops without a position and asks for no start position', async () => {
    const { m } = await open((c) => {
      const b = c.body as { audio_stream?: number };
      return b.audio_stream === undefined ? session('s1', 1, 0) : session('s2', b.audio_stream, 0);
    });
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Director');
    await waitFor(() => expect(document.querySelector('video')?.getAttribute('src')).toContain('/s2/'));
    const posts = m.find('POST', '/api/v1/playback/sessions');
    expect(posts[1]!.body).toEqual({ item_id: 'film-1', capabilities: expect.anything(), media_file_id: 'file-1', audio_stream: 3 });
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')[0]!.body).toEqual({});
  });

  it('reports progress after a switch to the new session id only', async () => {
    const { m } = await open((c) => {
      const b = c.body as { audio_stream?: number };
      return b.audio_stream === undefined ? session('s1', 1, 0) : session('s2', b.audio_stream, 12_000);
    });
    const old = document.querySelector('video')!;
    fireEvent.loadedMetadata(old);
    old.currentTime = 12;
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Commentary');
    await waitFor(() => expect(document.querySelector('video')?.getAttribute('src')).toContain('/s2/'));
    const el = document.querySelector('video')!;
    fireEvent.loadedMetadata(el);
    el.currentTime = 20;
    fireEvent.pause(el);
    await waitFor(() => expect(m.find('POST', '/api/v1/playback/sessions/s2/progress').length).toBeGreaterThan(0));
    expect(m.find('POST', '/api/v1/playback/sessions/s2/progress')[0]!.body).toEqual({ position_ms: 20_000, state: 'paused' });
    expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')).toHaveLength(0);
  });

  it('with no default text track none is on; with two defaults one is on; a missing language leaves no srclang', async () => {
    await open(() => session('s1', 1, 0, [{ ...sub, key: 'e2', name: 'A', format: 'srt', default: false, url: '/x/a.vtt' }, { ...sub, key: 'e3', name: 'B', language: 'fr', format: 'srt', default: false, url: '/x/b.vtt' }]));
    expect(trackAttrs()).toEqual([[null, false], ['fr', false]]);
    cleanup();
    await open(() => session('s1', 1, 0, [{ ...sub, key: 'e2', name: 'A', language: 'en', format: 'srt', default: true, url: '/x/a.vtt' }, { ...sub, key: 'e3', name: 'B', language: 'fr', format: 'srt', default: true, url: '/x/b.vtt' }]));
    expect(trackAttrs().filter(([, d]) => d)).toHaveLength(1);
  });

  it('skips a text track that has no url and one that is not deliverable, and lists neither as an image', async () => {
    await open(() => session('s1', 1, 0, [{ ...sub, key: 'e2', name: 'NoUrl', format: 'srt', default: true }, { ...sub, key: 'e3', name: 'Late', format: 'srt', default: false, deliverable: false }]));
    expect(document.querySelectorAll('video track')).toHaveLength(0);
    expect(screen.queryByText(/Not shown in the browser/)).toBeNull();
  });

  it('shows no audio chooser for a file with one audio track', async () => {
    await open(() => ({ status: 201, body: { ...session('s1', 1, 0).body, audio_tracks: [audio(1, 'English', true)] } }));
    expect(screen.queryByRole('combobox', { name: 'Audio' })).toBeNull();
  });

  it('leaves no timer behind when the page goes while a WebVTT retry waits, and stops the session once', async () => {
    const { m, page } = await open(() => session('s1', 1, 0, [{ ...sub, key: 'e2', name: 'A', language: 'en', format: 'srt', default: true, url: '/x/a.vtt' }]));
    vi.useFakeTimers();
    const err = vi.spyOn(console, 'error').mockImplementation(() => {});
    act(() => void document.querySelector('video track')!.dispatchEvent(new Event('error')));
    const clear = vi.spyOn(globalThis, 'clearTimeout');
    page.unmount();
    // The retry's timer is cleared by the unmount, and nothing it would have done runs later.
    expect(clear).toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(document.querySelectorAll('track')).toHaveLength(0);
    expect(err).not.toHaveBeenCalled();
    vi.useRealTimers();
    await new Promise((r) => setTimeout(r, 10));
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1);
  });

  it('after a failed switch, Play starts a session and the audio choice works again', async () => {
    let n = 0;
    const { m } = await open((c) => {
      n++;
      const b = c.body as { audio_stream?: number };
      if (n === 2) return { status: 503, body: { code: 'busy', title: 'busy', status: 503 } };
      return session(`s${n === 1 ? 1 : n - 1}`, b.audio_stream ?? 1, 0);
    });
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Commentary');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    await waitFor(() => expect(document.querySelector('video')?.getAttribute('src')).toContain('/s2/'));
    const sel = screen.getByRole('combobox', { name: 'Audio' });
    expect((sel as HTMLSelectElement).disabled).toBe(false);
    await userEvent.selectOptions(sel, 'Director');
    await waitFor(() => expect(document.querySelector('video')?.getAttribute('src')).toContain('/s3/'));
    expect(m.find('POST', '/api/v1/playback/sessions')).toHaveLength(4);
  });

  it('a double click on Play makes one session', async () => {
    let n = 0;
    const { m } = await open((c) => {
      n++;
      void c;
      return n === 1 ? { status: 503, body: { code: 'busy', title: 'busy', status: 503 } } : session(`s${n - 1}`, 1, 0);
    });
    const play = await screen.findByRole('button', { name: 'Play' });
    fireEvent.click(play);
    fireEvent.click(play);
    await waitFor(() => expect(document.querySelector('video')).not.toBeNull());
    await new Promise((r) => setTimeout(r, 20));
    expect(m.find('POST', '/api/v1/playback/sessions')).toHaveLength(2);
  });
});
