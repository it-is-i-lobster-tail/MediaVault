import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fx from '../test/fixtures';
import { mockApi } from '../test/mockApi';
import { Site } from './Site';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Site />);
}

const album = { id: 'a'.repeat(32), title: 'Blue Hour', album_artist: { id: 'b'.repeat(32), name: 'The Lanterns' }, year: 2019, track_count: 1 };
const track = { id: 'c'.repeat(32), title: 'First Light', track_number: 1, duration_ms: 185000, available: true };

describe('the media pages', () => {
  it('uses the app session, not the admin one', async () => {
    const m = mockApi({ 'GET /v1/albums': { body: { albums: [], next_cursor: '' } } });
    open('/music');
    expect(await screen.findByText('No music yet.')).toBeTruthy();
    expect(m.calls.every((c) => c.headers.get('X-MediaVault-Session') === 'app')).toBe(true);
  });

  it('plays a track from an album with the browser’s own player', async () => {
    mockApi({ 'GET /v1/albums': { body: { albums: [album], next_cursor: '' } }, [`GET /v1/albums/${album.id}`]: { body: { album, tracks: [track] } } });
    open('/music');
    await userEvent.click(await screen.findByRole('link', { name: 'Blue Hour' }));
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    const audio = document.querySelector('audio')!;
    expect(audio.getAttribute('src')).toBe(`/v1/music/tracks/${track.id}/audio`);
  });

  describe('keeps the cookie the audio element uses fresh', () => {
    const minute = 60_000;
    // Tokens as the server answers a browser: blanked, with their expiry.
    const tokens = () => ({ body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + 15 * minute, refresh_expires_at: Date.now() + 30 * 24 * 60 * minute, server_time: Date.now() } });
    afterEach(() => {
      vi.useRealTimers();
    });

    // The access token as the server sees it: a refresh renews it.
    const access = { expired: false };
    async function playerOpen(routes: Parameters<typeof mockApi>[0] = {}) {
      access.expired = false;
      const m = mockApi({
        'GET /v1/albums': { body: { albums: [album], next_cursor: '' } },
        [`GET /v1/albums/${album.id}`]: { body: { album, tracks: [track] } },
        'GET /core/v1/me': () => (access.expired ? { status: 401, body: { code: 'unauthenticated' } } : { body: fx.adminUser }),
        'POST /core/v1/auth/refresh': () => {
          access.expired = false;
          return tokens();
        },
        ...routes,
      });
      open(`/music/albums/${album.id}`);
      await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
      return { m, audio: document.querySelector('audio')! };
    }
    const refreshes = (m: ReturnType<typeof mockApi>) => m.find('POST', '/core/v1/auth/refresh').length;

    it('refreshes before the access token expires while it plays, and not while nothing plays', async () => {
      const { m, audio } = await playerOpen();
      vi.useFakeTimers();
      await act(() => vi.advanceTimersByTimeAsync(30 * minute));
      expect(refreshes(m)).toBe(0);

      act(() => void audio.dispatchEvent(new Event('playing')));
      await act(() => vi.advanceTimersByTimeAsync(0));
      // The page did not sign in itself, so it learns the expiry by refreshing.
      expect(refreshes(m)).toBe(1);
      await act(() => vi.advanceTimersByTimeAsync(14 * minute));
      expect(refreshes(m)).toBe(2);
      await act(() => vi.advanceTimersByTimeAsync(14 * minute));
      expect(refreshes(m)).toBe(3);

      act(() => void audio.dispatchEvent(new Event('pause')));
      await act(() => vi.advanceTimersByTimeAsync(60 * minute));
      expect(refreshes(m)).toBe(3);
    });

    it('after a failed load refreshes once and resumes where it was', async () => {
      const load = vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
      const play = vi.spyOn(HTMLMediaElement.prototype, 'play').mockImplementation(() => Promise.resolve());
      const { m, audio } = await playerOpen();
      let at = 0;
      Object.defineProperty(audio, 'currentTime', { configurable: true, get: () => at, set: (v: number) => (at = v) });
      at = 931.5;
      load.mockClear();
      play.mockClear();

      access.expired = true;
      await act(async () => void audio.dispatchEvent(new Event('error')));
      await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
      expect(refreshes(m)).toBe(1);
      at = 0;
      act(() => void audio.dispatchEvent(new Event('loadedmetadata')));
      expect(at).toBe(931.5);
      expect(play).toHaveBeenCalledTimes(1);

      // A second failure before it plays again is not retried.
      await act(async () => void audio.dispatchEvent(new Event('error')));
      expect(refreshes(m)).toBe(1);
      expect(load).toHaveBeenCalledTimes(1);
    });

    it('after a failed load with cookies another tab already renewed, reloads without rotating them', async () => {
      const load = vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
      const { m, audio } = await playerOpen();
      load.mockClear();
      await act(async () => void audio.dispatchEvent(new Event('error')));
      await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
      expect(refreshes(m)).toBe(0);
    });

    it('signs the page out when the refresh after a failed load is refused', async () => {
      const no = { status: 401, body: { code: 'unauthenticated' } };
      const { audio } = await playerOpen({ 'POST /core/v1/auth/refresh': no });
      access.expired = true;
      await act(async () => void audio.dispatchEvent(new Event('error')));
      expect(await screen.findByText('Your session ended. Sign in again.')).toBeTruthy();
    });
  });

  it('says so when music, audiobooks and podcasts are off', async () => {
    mockApi();
    open('/audiobooks');
    expect(await screen.findByText(/Not available on this server/)).toBeTruthy();
  });

  it('starts a play session for a film and plays a file the browser can take', async () => {
    const film = { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false } };
    const m = mockApi({
      'GET /api/v1/items/film-1': { body: film },
      'GET /api/v1/items/film-1/children': { body: { items: [], next_cursor: null } },
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'direct', url: '/api/v1/play/s1/tok/file', audio_tracks: [], subtitle_tracks: [] } },
    });
    open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    await screen.findByRole('heading', { level: 1, name: 'Night Train' });
    expect(document.querySelector('video')!.getAttribute('src')).toBe('/api/v1/play/s1/tok/file');
    const body = m.find('POST', '/api/v1/playback/sessions')[0]!.body as { item_id: string; capabilities: { video_codecs: string[] } };
    expect(body.item_id).toBe('film-1');
    expect(body.capabilities.video_codecs).toEqual(['h264']);
  });

  it('explains a file that needs converting where the browser cannot play HLS', async () => {
    mockApi({
      'GET /api/v1/items/film-1': { body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', can_download: false, child_count: 0, artwork: {}, user_data: { played: false } } },
      'GET /api/v1/items/film-1/children': { body: { items: [], next_cursor: null } },
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'hls', url: '/api/v1/play/s1/tok/master.m3u8', audio_tracks: [], subtitle_tracks: [] } },
    });
    open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    expect(await screen.findByText(/needs converting/)).toBeTruthy();
    expect(document.querySelector('video')).toBeNull();
  });
});
