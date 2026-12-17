import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it } from 'vitest';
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

  it('says so when music, audiobooks and podcasts are off', async () => {
    mockApi();
    open('/audiobooks');
    expect(await screen.findByText(/Not available on this server/)).toBeTruthy();
  });

  it('starts a play session for a film and plays a file the browser can take', async () => {
    const film = { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', child_count: 0, user_data: { played: false } };
    const m = mockApi({
      'GET /api/v1/items/film-1': { body: film },
      'GET /api/v1/items/film-1/children': { body: { items: [], next_cursor: null } },
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'direct', url: '/api/v1/play/s1/tok/file' } },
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
      'GET /api/v1/items/film-1': { body: { id: 'film-1', library_id: 'lib-1', kind: 'movie', title: 'Night Train', child_count: 0, user_data: { played: false } } },
      'GET /api/v1/items/film-1/children': { body: { items: [], next_cursor: null } },
      'POST /api/v1/playback/sessions': { status: 201, body: { id: 's1', mode: 'hls', url: '/api/v1/play/s1/tok/master.m3u8' } },
    });
    open('/video/items/film-1');
    await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
    expect(await screen.findByText(/needs converting/)).toBeTruthy();
    expect(document.querySelector('video')).toBeNull();
  });
});
