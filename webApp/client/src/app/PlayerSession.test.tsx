import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as fx from '../test/fixtures';
import { mockApi } from '../test/mockApi';
import { Site } from './Site';

const album = { id: 'a'.repeat(32), title: 'Blue Hour', album_artist: { id: 'b'.repeat(32), name: 'The Lanterns' }, year: 2019, track_count: 1 };
const track = { id: 'c'.repeat(32), title: 'First Light', track_number: 1, duration_ms: 185000, available: true };
const minute = 60_000;

async function playing(routes: Parameters<typeof mockApi>[0]) {
  const m = mockApi({ 'GET /v1/albums': { body: { albums: [album], next_cursor: '' } }, [`GET /v1/albums/${album.id}`]: { body: { album, tracks: [track] } }, ...routes });
  window.history.replaceState(null, '', `/music/albums/${album.id}`);
  render(<Site />);
  await userEvent.click(await screen.findByRole('button', { name: 'Play' }));
  return { m, audio: document.querySelector('audio')! };
}

describe('the player and the session', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('takes the audio element out of the page when a refresh while it plays is refused', async () => {
    let answer: 'ok' | 'no' = 'ok';
    const ok = () => ({ body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + 15 * minute, server_time: Date.now() } });
    const { audio } = await playing({ 'POST /core/v1/auth/refresh': () => (answer === 'ok' ? ok() : { status: 401, body: { code: 'unauthenticated' } }) });
    vi.useFakeTimers();
    act(() => void audio.dispatchEvent(new Event('playing')));
    await act(() => vi.advanceTimersByTimeAsync(0));
    answer = 'no';
    await act(() => vi.advanceTimersByTimeAsync(15 * minute));
    vi.useRealTimers();
    expect(await screen.findByText('Your session ended. Sign in again.')).toBeTruthy();
    expect(document.querySelector('audio')).toBeNull();
  });

  it('does not reload in a loop when the failure is not about the session', async () => {
    const load = vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockImplementation(() => Promise.resolve());
    // The access token expires once; the refresh renews it.
    let expired = false;
    const { m, audio } = await playing({
      'GET /core/v1/me': () => (expired ? { status: 401, body: { code: 'unauthenticated' } } : { body: fx.adminUser }),
      'POST /core/v1/auth/refresh': () => {
        expired = false;
        return { body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + 15 * minute, server_time: Date.now() } };
      },
    });
    expired = true;
    load.mockClear();
    // The refresh works, the file is just broken: it errors again and again.
    for (let i = 0; i < 5; i++) {
      await act(async () => void audio.dispatchEvent(new Event('error')));
      await act(async () => void audio.dispatchEvent(new Event('loadedmetadata')));
    }
    await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
    expect(m.find('POST', '/core/v1/auth/refresh')).toHaveLength(1);
  });

  it('puts no token in the audio URL or in storage', async () => {
    const { audio } = await playing({});
    expect(audio.getAttribute('src')).toBe(`/v1/music/tracks/${track.id}/audio`);
    expect(window.localStorage.length + window.sessionStorage.length).toBe(0);
  });

  it('keeps playing through a refresh the server could not answer', async () => {
    let answers = 0;
    const { m, audio } = await playing({
      'POST /core/v1/auth/refresh': () => (++answers === 1 ? { status: 503, body: {} } : { body: { access_token: '', refresh_token: '', access_expires_at: Date.now() + 15 * minute, server_time: Date.now() } }),
    });
    vi.useFakeTimers();
    act(() => void audio.dispatchEvent(new Event('playing')));
    // The module remembers the expiry an earlier test left: wait out any.
    await act(() => vi.advanceTimersByTimeAsync(15 * minute));
    vi.useRealTimers();
    expect(answers).toBeGreaterThanOrEqual(2);
    expect(m.find('POST', '/core/v1/auth/refresh').length).toBe(answers);
    expect(document.querySelector('audio')).toBe(audio);
    expect(screen.queryByText('Your session ended. Sign in again.')).toBeNull();
  });
});
