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
      body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } },
    },
    'POST /api/v1/playback/sessions': (c: Call) => create(c) as never,
    ...stopRoutes,
  });
  window.history.replaceState(null, '', '/video/items/film-1');
  const page = render(<Site />);
  await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
  return { m, page };
}

const trackAttrs = () => [...document.querySelectorAll('video track')].map((t) => [t.getAttribute('srclang'), t.hasAttribute('default')]);

describe('video tracks: edge cases', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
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
});
