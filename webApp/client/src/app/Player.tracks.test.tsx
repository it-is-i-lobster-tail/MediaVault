import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import axe from 'axe-core';
import { act } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mockApi, type Call } from '../test/mockApi';
import { Site } from './Site';

function fire(el: Element, type: string) {
  act(() => void el.dispatchEvent(new Event(type)));
}

const sub = { forced: false, sdh: false, external: false };
const subtitles = [
  { ...sub, key: 'e2', name: 'English', language: 'en', format: 'srt', default: false, deliverable: true, url: '/api/v1/play/s1/tok/subs/e2.vtt' },
  { ...sub, key: 'e3', name: 'Français', language: 'fr', format: 'ass', default: true, deliverable: true, url: '/api/v1/play/s1/tok/subs/e3.vtt' },
  { ...sub, key: 'e4', name: 'Deutsch (PGS)', language: 'de', format: 'pgs', default: false, deliverable: false, image: true, image_url: '/api/v1/play/s1/tok/subs/e4.sup' },
];
const audio = (stream: number, name: string, selected: boolean) => ({ stream, name, codec: 'aac', channels: 2, default: stream === 1, delivery: 'copy', selected });

function session(id: string, stream: number, resume: number, mode = 'direct') {
  return {
    status: 201,
    body: {
      id,
      mode,
      media_file_id: 'file-1',
      url: `/api/v1/play/${id}/tok/file`,
      resume_position_ms: resume,
      audio_tracks: [audio(1, 'English', stream === 1), audio(2, 'Commentary', stream === 2)],
      subtitle_tracks: subtitles,
    },
  };
}

async function open(mode = 'direct') {
  // The last test's page stops its session a tick after it goes: not into this test's mock.
  cleanup();
  await new Promise((r) => setTimeout(r, 0));
  const m = mockApi({
    'GET /api/v1/items/film-1': {
      body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false, play_count: 0, favourite: false, position_ms: 0 } },
    },
    'POST /api/v1/playback/sessions': (c: Call) => {
      const b = c.body as { audio_stream?: number; start_position_ms?: number };
      return b.audio_stream === undefined ? session('s1', 1, 0, mode) : session('s2', b.audio_stream, b.start_position_ms ?? 0);
    },
    'POST /api/v1/playback/sessions/s1/progress': { status: 204 },
    'DELETE /api/v1/playback/sessions/s1': { status: 204 },
    'DELETE /api/v1/playback/sessions/s2': { status: 204 },
  });
  window.history.replaceState(null, '', '/video/items/film-1');
  const page = render(<Site />);
  return { m, page };
}

describe('video subtitles and audio tracks', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('gives a direct session one track element per text track, the default one on', async () => {
    await open();
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    const tracks = [...document.querySelectorAll('video track')] as HTMLTrackElement[];
    expect(tracks.map((t) => [t.getAttribute('src'), t.label, t.srclang, t.kind, t.default])).toEqual([
      ['/api/v1/play/s1/tok/subs/e2.vtt', 'English', 'en', 'subtitles', false],
      ['/api/v1/play/s1/tok/subs/e3.vtt', 'Français', 'fr', 'subtitles', true],
    ]);
    expect(screen.getByText(/Not shown in the browser/).textContent).toContain('Deutsch (PGS)');
  });

  it('leaves the subtitles of an HLS session to the browser, which shows its renditions', async () => {
    vi.spyOn(HTMLMediaElement.prototype, 'canPlayType').mockReturnValue('maybe');
    await open('hls');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    expect(document.querySelector('video')).not.toBeNull();
    expect(document.querySelectorAll('video track')).toHaveLength(0);
    expect(screen.getByText(/Not shown in the browser/).textContent).toContain('Deutsch (PGS)');
    expect(screen.queryByRole('combobox', { name: 'Audio' })).toBeNull();
  });

  it('asks again, a bounded number of times, for a WebVTT that is not ready', async () => {
    await open();
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    vi.useFakeTimers();
    const fr = () => document.querySelector('video track[srclang="fr"]')!;
    const first = fr();
    fire(first, 'error');
    await act(() => vi.advanceTimersByTimeAsync(5_000));
    expect(fr()).not.toBe(first);
    expect(fr().getAttribute('src')).toBe('/api/v1/play/s1/tok/subs/e3.vtt');
    for (let i = 0; i < 10; i++) {
      fire(fr(), 'error');
      await act(() => vi.advanceTimersByTimeAsync(5_000));
    }
    const last = fr();
    fire(last, 'error');
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(fr()).toBe(last);
  });

  it('switches the audio track: stops the old session once, starts one with the track, and resumes there', async () => {
    const { m, page } = await open();
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    const old = document.querySelector('video')!;
    fire(old, 'loadedmetadata');
    old.currentTime = 754.321;
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Audio' }), 'Commentary');

    await waitFor(() => expect(document.querySelector('video')?.getAttribute('src')).toBe('/api/v1/play/s2/tok/file'));
    const posts = m.find('POST', '/api/v1/playback/sessions');
    expect(posts).toHaveLength(2);
    expect(posts[1]!.body).toMatchObject({ item_id: 'film-1', media_file_id: 'file-1', audio_stream: 2, start_position_ms: 754_321 });
    const stops = m.find('DELETE', '/api/v1/playback/sessions/s1');
    expect(stops).toHaveLength(1);
    expect(stops[0]!.body).toEqual({ position_ms: 754_321 });
    // The old session is stopped before the new one is created, which would end it.
    expect(m.calls.indexOf(stops[0]!)).toBeLessThan(m.calls.indexOf(posts[1]!));
    expect(m.find('POST', '/api/v1/playback/sessions/s1/progress')).toHaveLength(0);

    const el = document.querySelector('video')!;
    fire(el, 'loadedmetadata');
    expect(el.currentTime).toBeCloseTo(754.321);
    expect((screen.getByRole('combobox', { name: 'Audio' }) as HTMLSelectElement).value).toBe('2');

    page.unmount();
    await new Promise((r) => setTimeout(r, 10));
    expect(m.find('DELETE', '/api/v1/playback/sessions/s1')).toHaveLength(1);
    expect(m.find('DELETE', '/api/v1/playback/sessions/s2')).toHaveLength(1);
  });

  it('finds nothing for axe on a playing film with tracks', async () => {
    await open();
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    const r = await axe.run(document.body, {
      runOnly: { type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice'] },
      rules: { 'color-contrast': { enabled: false }, region: { enabled: false } },
    });
    expect(r.violations.map((v) => v.id)).toEqual([]);
  }, 20_000);
});
