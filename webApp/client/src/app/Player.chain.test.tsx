import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { act } from 'react';
import { describe, expect, it } from 'vitest';
import { mockApi, type Call } from '../test/mockApi';
import { Site } from './Site';

function open(path: string) {
  window.history.replaceState(null, '', path);
  return render(<Site />);
}
function fire(el: HTMLMediaElement | Window, type: string) {
  act(() => void el.dispatchEvent(new Event(type)));
}
const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));
const digest = 'e'.repeat(64);
const rv = (n: number) => String(n).padStart(32, '0');

/** One book (id by letter) on a server that enforces If-Match; putDelay holds a write back before the server sees it. */
function server(letter: string, putDelay = 0) {
  const bookId = letter.repeat(32);
  const part = (n: number) => ({ id: String(n).repeat(32), index: n, start_ms: n * 600_000, codec: 'mp3', duration_ms: 600_000, media_revision: digest, available: true, chapters: [] });
  let rev = 1;
  let stored: { track_id: string; position_ms: number; media_revision: string; completed: boolean } | undefined = { track_id: part(0).id, position_ms: 10_000, media_revision: digest, completed: false };
  const m = mockApi({
    [`GET /v1/books/${bookId}`]: { body: { id: bookId, library_id: 'family', title: 'Long Walk', author: 'A', narrator: '', series: '', available: true, artwork_hash: null, duration_ms: 1_200_000, track_count: 2, tracks: [part(0), part(1)] } },
    [`GET /v1/me/progress/${bookId}`]: () => ({ body: { ...stored, revision: rv(rev) } }),
    [`PUT /v1/me/progress/${bookId}`]: (c: Call) => {
      if (c.headers.get('If-Match') !== `"${rv(rev)}"`) return { status: 412, body: { code: 'stale_revision' } };
      stored = c.body as typeof stored;
      rev++;
      return { body: { ...stored, revision: rv(rev) } };
    },
  });
  if (putDelay) {
    const real = globalThis.fetch;
    globalThis.fetch = (async (input: Request | string, init?: RequestInit) => {
      const req = typeof input === 'string' ? undefined : input;
      if (req?.method === 'PUT') await wait(putDelay);
      return real(input, init);
    }) as typeof fetch;
  }
  return { m, bookId, part, saved: () => stored, otherDevice: (position_ms: number) => ((stored = { ...stored!, position_ms }), rev++) };
}

async function play(n: number) {
  await userEvent.click(screen.getAllByRole('button', { name: 'Play' })[n]!);
  await waitFor(() => expect(document.querySelector('audio')).not.toBeNull());
  await wait(10);
  return document.querySelector('audio')!;
}

describe('revision chaining across plays', () => {
  it('a late save of the old part, answered after the new part read, does not make the new part stale', async () => {
    const s = server('c', 60);
    open(`/audiobooks/${s.bookId}`);
    await screen.findAllByRole('button', { name: 'Play' });
    await play(0);
    document.querySelector('audio')!.currentTime = 20;
    await play(1); // the old part's stop save is still on its way
    const el = document.querySelector('audio')!;
    el.currentTime = 33;
    fire(el, 'pause');
    await wait(250);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(s.saved()).toMatchObject({ track_id: s.part(1).id, position_ms: 33_000 });
  });

  it('after another device saved (412), a new play reads the new place and saves again', async () => {
    const s = server('d');
    open(`/audiobooks/${s.bookId}`);
    await screen.findAllByRole('button', { name: 'Play' });
    let el = await play(0);
    s.otherDevice(99_000);
    el.currentTime = 15;
    fire(el, 'pause');
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(s.saved()!.position_ms).toBe(99_000); // never overwritten
    el = await play(1);
    await wait(30);
    el.currentTime = 7;
    fire(el, 'pause');
    await wait(50);
    expect(s.saved()).toMatchObject({ track_id: s.part(1).id, position_ms: 7_000 });
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('pagehide followed by unmount saves once', async () => {
    const s = server('f');
    const page = open(`/audiobooks/${s.bookId}`);
    await screen.findAllByRole('button', { name: 'Play' });
    const el = await play(0);
    el.currentTime = 42;
    fire(window, 'pagehide');
    await wait(30);
    page.unmount();
    await wait(30);
    const puts = s.m.find('PUT', `/v1/me/progress/${s.bookId}`);
    expect(puts).toHaveLength(1);
    expect(puts[0]!.body).toMatchObject({ position_ms: 42_000 });
  });
});
