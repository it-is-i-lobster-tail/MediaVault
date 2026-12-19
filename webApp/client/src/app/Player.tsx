import { useCallback, useEffect, useRef, useState, type RefObject } from 'react';
import { api, ApiError, getSession, keepSessionFresh, onRefreshed, refreshSession, retryWaits, subscribeSession, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, ErrorNote, Loading, Name } from '../components/ui';
import { useAction, useLoad } from '../hooks';

/** How often a playing element says where it is; the servers keep at most one position per 5 s. */
const reportEvery = 10_000;

/** A position as a clock: "3:07" or "1:02:03". */
function clock(ms: number): string {
  const s = Math.floor(ms / 1000);
  const h = Math.floor(s / 3600);
  const mm = String(Math.floor((s % 3600) / 60));
  const ss = String(s % 60).padStart(2, '0');
  return h > 0 ? `${h}:${mm.padStart(2, '0')}:${ss}` : `${mm}:${ss}`;
}

/**
 * What a playing element says. ms is undefined when it has no position worth
 * keeping (nothing played yet, or reloading after a failure): a 0 then would
 * overwrite the place it was started from.
 */
type Report = (state: 'playing' | 'paused' | 'ended' | 'stopped', ms?: number) => void;

/**
 * Starts the element at startMs and reports where it is: every 10 s while it
 * plays, on pause, at the end, and once when it goes away.
 */
function usePosition(ref: RefObject<HTMLMediaElement | null>, startMs: number, report: Report) {
  // StrictMode mounts twice in development: a stop that a mount follows at
  // once is not a stop, and must not end a video's play session.
  const stopping = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => {
    clearTimeout(stopping.current);
    const el = ref.current;
    if (!el) return;
    const at = () => (el.currentTime > 0 ? Math.round(el.currentTime * 1000) : undefined);
    const seek = () => {
      el.currentTime = startMs / 1000;
    };
    if (startMs > 0) {
      if (el.readyState >= HTMLMediaElement.HAVE_METADATA) seek();
      else el.addEventListener('loadedmetadata', seek, { once: true });
    }
    let tick: ReturnType<typeof setInterval> | undefined;
    const quiet = () => {
      clearInterval(tick);
      tick = undefined;
    };
    const playing = () => {
      quiet();
      tick = setInterval(() => report('playing', at()), reportEvery);
    };
    const paused = () => {
      quiet();
      // At the end the element pauses before it ends; that is reported as the end.
      if (!el.ended) report('paused', at());
    };
    // After the end the place is what the end report chose (the next part,
    // or finished): the stop carries no position that would undo it.
    let finished = false;
    const ended = () => {
      quiet();
      finished = true;
      report('ended', at());
    };
    const started = () => {
      finished = false;
    };
    // A closing tab runs no unmount: it stops here, and only once.
    let gone = false;
    const stop = () => {
      if (gone) return;
      gone = true;
      quiet();
      report('stopped', finished ? undefined : at());
    };
    el.addEventListener('playing', playing);
    el.addEventListener('play', started);
    el.addEventListener('pause', paused);
    el.addEventListener('ended', ended);
    window.addEventListener('pagehide', stop);
    return () => {
      quiet();
      el.removeEventListener('loadedmetadata', seek);
      el.removeEventListener('playing', playing);
      el.removeEventListener('play', started);
      el.removeEventListener('pause', paused);
      el.removeEventListener('ended', ended);
      window.removeEventListener('pagehide', stop);
      const ms = finished ? undefined : at();
      stopping.current = setTimeout(() => {
        if (!gone) report('stopped', ms);
        gone = true;
      }, 0);
    };
  }, [ref, startMs, report]);
}

/**
 * The audio routes take this page's session cookie, as the element's
 * requests carry no header a script could add: the cookie is kept fresh
 * while it plays, and a load that failed (a token that expired anyway, say
 * after the computer slept) is retried once after a refresh, from where it
 * stopped.
 */
function useCookieSession(ref: RefObject<HTMLMediaElement | null>, src: string) {
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    let stop: (() => void) | undefined;
    let retried = false;
    let last = 0;
    const halt = () => {
      stop?.();
      stop = undefined;
    };
    const playing = () => {
      retried = false;
      stop ??= keepSessionFresh();
    };
    const progress = () => {
      if (el.currentTime > 0) last = el.currentTime;
    };
    const failed = () => {
      halt();
      if (retried) return;
      retried = true;
      const at = el.currentTime || last;
      void refreshSession().then((r) => {
        if (r !== 'ok' || ref.current !== el) return;
        el.addEventListener(
          'loadedmetadata',
          () => {
            el.currentTime = at;
            void el.play().catch(() => {});
          },
          { once: true },
        );
        el.load();
      });
    };
    el.addEventListener('playing', playing);
    el.addEventListener('pause', halt);
    el.addEventListener('ended', halt);
    el.addEventListener('timeupdate', progress);
    el.addEventListener('error', failed);
    return () => {
      halt();
      el.removeEventListener('playing', playing);
      el.removeEventListener('pause', halt);
      el.removeEventListener('ended', halt);
      el.removeEventListener('timeupdate', progress);
      el.removeEventListener('error', failed);
    };
  }, [ref, src]);
}

/** Where an audiobook track or an episode was left, and how to keep it. */
export interface Resume {
  startMs: number;
  /** Saves a position; ended says the element played to the end. */
  save: (ms: number, ended: boolean) => void;
  /** Set when a save failed. */
  onError?: (e: Error) => void;
}

/** What an audio page plays: resume loads the stored position when it is started. */
export interface Playing {
  src: string;
  title: string;
  resume?: () => Promise<Resume>;
}

const noReport: Report = () => {};

function AudioElement({ src, resume }: { src: string; resume?: Resume }) {
  const ref = useRef<HTMLAudioElement>(null);
  const report = useCallback<Report>(
    (state, ms) => {
      if (!resume || ms === undefined) return;
      resume.save(ms, state === 'ended');
    },
    [resume],
  );
  useCookieSession(ref, src);
  usePosition(ref, resume?.startMs ?? 0, resume ? report : noReport);
  return <audio ref={ref} src={src} controls autoPlay preload="metadata" />;
}

/** Loads the stored position, then plays from it. */
function Resumed({ src, resume }: { src: string; resume: () => Promise<Resume> }) {
  const [saveError, setSaveError] = useState<Error>();
  const r = useLoad(async () => {
    const res = await resume();
    res.onError = setSaveError;
    return res;
  }, [src]);
  if (r.error) return <ErrorNote error={r.error} onRetry={r.reload} />;
  if (r.loading || !r.data) return <Loading />;
  return (
    <>
      <ErrorNote error={saveError} />
      <AudioElement src={src} resume={r.data} />
    </>
  );
}

/** The browser's own audio player. */
export function AudioPlayer({ src, title, resume }: Playing) {
  return (
    <div className="player" role="region" aria-label={`Playing ${title}`}>
      <p>
        <Name>{title}</Name>
      </p>
      {resume ? <Resumed key={src} src={src} resume={resume} /> : <AudioElement key={src} src={src} />}
    </div>
  );
}

type Precondition = { 'If-Match': string } | { 'If-None-Match': '*' };

interface Writer<B> {
  write: (body: B) => void;
  /** How many writes have been answered; taken before reading the stored position. */
  answered: () => number;
  /**
   * Starts a play from the stored position read when answered() was n. A
   * write answered since then holds a newer revision than that read.
   */
  arm: (revision: string | undefined, n: number, onError: (e: Error) => void) => void;
}

/** One writer per book or episode, so every play of it, its parts included, chains on one revision. */
const writers = new Map<string, Writer<never>>();

/**
 * Whether a failed write can work later: the network, the server being busy
 * or down, or a 401 left over after a refresh that could not be answered.
 */
function retryable(e: unknown): boolean {
  return !(e instanceof ApiError) || e.status >= 500 || [401, 408, 429].includes(e.status);
}

/**
 * Writes a position the server keeps under a revision: one write at a time,
 * each against the revision the last returned, and none that repeats the
 * last. A stale revision (another device saved meanwhile) ends the writing
 * until the next play: the server's rule is to let the listener choose,
 * never to overwrite; a refusal that will not change (the book gone, the
 * access removed) ends it the same way. A failure that can pass keeps the
 * newest unsaved position and tries it again, sooner when a refresh works,
 * until the session ends: a listener's place is not lost to a server or
 * network that was away. read gets what is stored, with its revision.
 */
function revisionWriter<B extends object>(
  key: string,
  put: (body: B, pre: Precondition) => Promise<{ revision: string }>,
  read: () => Promise<({ revision: string } & Partial<Record<keyof B, unknown>>) | undefined>,
): Writer<B> {
  const known = writers.get(key) as Writer<B> | undefined;
  if (known) return known;
  let pending: { body: B; key: string } | undefined;
  let busy = false;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let failures = 0;
  // Bodies sent since the last answer whose own answers were lost: the server may hold any one of them.
  let lost: { body: B; key: string }[] = [];
  let revision: string | undefined;
  let last = '';
  let halted = false;
  let failed: (e: Error) => void = () => {};
  let answered = 0;
  const send = async () => {
    if (busy) return;
    busy = true;
    clearTimeout(retry);
    retry = undefined;
    while (pending && !halted) {
      const p = pending;
      if (p.key === last) {
        pending = undefined;
        continue;
      }
      let e: unknown;
      try {
        revision = (await put(p.body, revision ? { 'If-Match': `"${revision}"` } : { 'If-None-Match': '*' })).revision;
        lost = [];
        answered++;
        last = p.key;
        failures = 0;
        if (pending === p) pending = undefined;
        continue;
      } catch (err) {
        e = err;
      }
      if (!(e instanceof ApiError)) lost.push(p);
      else if (e.status === 412 && lost.length > 0) {
        // After a lost answer a 412 may be this page's own write: when what is stored is a body sent, it was.
        try {
          const s = await read();
          const mine = s && lost.find((l) => holds(s, l.body));
          lost = [];
          if (mine) {
            // The newest body, when it is not the one stored, goes next against the stored revision.
            revision = s.revision;
            answered++;
            last = mine.key;
            failures = 0;
            continue;
          }
        } catch (err) {
          // No answer either: whether the server holds a lost body is still open, so they are kept.
          e = err;
        }
      }
      halted = !retryable(e);
      if (halted) pending = undefined;
      // One report per run of failures: the page shows that saving is behind, not each try.
      // A page that signed out shows the sign-in instead.
      if ((halted || failures === 0) && getSession().status !== 'signed-out') failed(e instanceof Error ? e : new Error(String(e)));
      if (pending) retry = setTimeout(() => void send(), retryWaits[Math.min(failures, retryWaits.length - 1)]);
      failures++;
      break;
    }
    busy = false;
  };
  const drop = () => {
    pending = undefined;
    clearTimeout(retry);
    retry = undefined;
  };
  subscribeSession(() => {
    if (getSession().status === 'signed-out') drop();
  });
  onRefreshed(() => {
    if (retry) void send();
  });
  const w: Writer<B> = {
    answered: () => answered,
    arm: (r, n, onError) => {
      if (n === answered) revision = r;
      last = '';
      halted = false;
      failures = 0;
      failed = onError;
    },
    // A new position goes at once, backoff or not: a pause or a closing page must not wait for a timer.
    write: (body) => {
      if (halted || getSession().status === 'signed-out') return;
      pending = { body, key: JSON.stringify(body) };
      void send();
    },
  };
  writers.set(key, w as Writer<never>);
  return w;
}

/** Whether a stored position has every field of body that it keeps (an update can carry more, such as a flag). */
function holds<B extends object>(stored: Partial<Record<keyof B, unknown>>, body: B): boolean {
  return (Object.keys(body) as (keyof B)[]).every((k) => !(k in stored) || stored[k] === body[k]);
}

/** The stored position, or undefined when there is none yet (404). */
async function stored<T>(get: () => Promise<T>): Promise<T | undefined> {
  try {
    return await get();
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) return undefined;
    throw e;
  }
}

type BookTrack = Schemas['BookTrack'];

function bookPosition(id: string) {
  return stored(async () => unwrap(await api.GET('/me/progress/{id}', { params: { path: { id } } })));
}

/**
 * Plays a book's track from the book's stored position when that is in this
 * track. At the end of a track the place moves to the start of the next; at
 * the end of the last the book is finished.
 */
export function bookResume(bookId: string, track: BookTrack, next: BookTrack | undefined): () => Promise<Resume> {
  return async () => {
    const w = revisionWriter(`book ${bookId}`, async (body: Schemas['BookPositionUpdate'], header: Precondition) =>
      unwrap(await api.PUT('/me/progress/{id}', { params: { path: { id: bookId }, header }, body, keepalive: true })),
      () => bookPosition(bookId),
    );
    const n = w.answered();
    const p = await bookPosition(bookId);
    const r: Resume = { startMs: p && !p.completed && p.track_id === track.id ? p.position_ms : 0, save: () => {} };
    w.arm(p?.revision, n, (e) => r.onError?.(e));
    r.save = (ms, ended) => {
      if (ended && next) w.write({ track_id: next.id, position_ms: 0, media_revision: next.media_revision, completed: false });
      else w.write({ track_id: track.id, position_ms: Math.min(ms, track.duration_ms), media_revision: track.media_revision, completed: ended });
    };
    return r;
  };
}

/** Where the book was left, for its page. */
export function BookPlace({ bookId, tracks }: { bookId: string; tracks: BookTrack[] }) {
  const p = useLoad(() => bookPosition(bookId), [bookId]).data;
  if (!p) return null;
  if (p.completed) return <Badge tone="ok">finished</Badge>;
  const t = tracks.find((t) => t.id === p.track_id);
  if (!t || (t.index === 0 && p.position_ms === 0)) return null;
  return (
    <p>
      Resume part {(t.index ?? 0) + 1} at {clock(p.position_ms)}
    </p>
  );
}

/** Plays an episode from its stored position when that is in the edition playing now. */
export function episodeResume(episode: Schemas['Episode']): (() => Promise<Resume>) | undefined {
  const edition = episode.edition_id;
  if (!edition) return undefined;
  return async () => {
    const path = { id: episode.id };
    const read = () => stored(async () => unwrap(await api.GET('/me/episodes/{id}/progress', { params: { path } })));
    const w = revisionWriter(`episode ${episode.id}`, async (body: Schemas['EpisodePositionUpdate'], header: Precondition) =>
      unwrap(await api.PUT('/me/episodes/{id}/progress', { params: { path, header }, body, keepalive: true })),
      read,
    );
    const n = w.answered();
    const p = await read();
    const same = p?.edition_id === edition;
    const r: Resume = { startMs: p && same && !p.completed ? p.position_ms : 0, save: () => {} };
    w.arm(p?.revision, n, (e) => r.onError?.(e));
    // Playing another edition moves the place to it: it is the one the listener chose.
    r.save = (ms, ended) => w.write({ edition_id: edition, position_ms: ms, completed: ended, accept_edition_change: p !== undefined && !same });
    return r;
  };
}

/** What a browser's own player can be trusted with, stated conservatively. */
const browserPlays: Video['Capabilities'] = { video_codecs: ['h264'], max_width: 1920, max_height: 1080, audio_codecs: ['aac'], max_audio_channels: 2, containers: ['mp4'] };

function hlsBuiltIn(): boolean {
  return document.createElement('video').canPlayType('application/vnd.apple.mpegurl') !== '';
}

type Session = Video['PlaySession'];

/** Sessions already stopped: an audio switch stops one before its element goes away, which would stop it again. */
const stopped = new WeakSet<Session>();

function stopSession(s: Session, ms?: number) {
  if (stopped.has(s)) return;
  stopped.add(s);
  void video.DELETE('/playback/sessions/{play_session_id}', { params: { path: { play_session_id: s.id } }, body: ms === undefined ? {} : { position_ms: ms }, keepalive: true }).catch(() => {});
}

/** How often, and how far apart, a WebVTT that is still being converted (503) is asked for. */
const subtitleTries = 6;
const subtitleWait = 5_000;

/**
 * A text track. A track element loads once, so a load that failed is
 * retried by replacing the element; the replacement keeps the mode the
 * viewer chose.
 */
function SubtitleTrack({ track, on }: { track: Video['PlaybackSubtitleTrack'] & { url: string }; on: boolean }) {
  const ref = useRef<HTMLTrackElement>(null);
  const [attempt, setAttempt] = useState(0);
  const mode = useRef<TextTrackMode>(undefined);
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    if (mode.current && el.track) el.track.mode = mode.current;
    let wait: ReturnType<typeof setTimeout> | undefined;
    const failed = () => {
      if (attempt + 1 >= subtitleTries) return;
      mode.current = el.track?.mode;
      wait = setTimeout(() => setAttempt(attempt + 1), subtitleWait);
    };
    el.addEventListener('error', failed);
    return () => {
      clearTimeout(wait);
      el.removeEventListener('error', failed);
    };
  }, [attempt]);
  return <track key={attempt} ref={ref} kind="subtitles" src={track.url} label={track.name} srcLang={track.language} default={on} />;
}

/**
 * Plays a session's file. Positions in a session are within its file, so
 * they go to the server as the element has them; the session ends when the
 * element goes away (another item, another page). In HLS the browser shows
 * the playlist's subtitle and audio renditions itself, so only a direct
 * session gets track elements and the audio choice.
 */
function SessionVideo({ session, switching, onAudio }: { session: Session; switching: boolean; onAudio: (stream: number, ms: number | undefined) => void }) {
  const ref = useRef<HTMLVideoElement>(null);
  const report = useCallback<Report>(
    (state, ms) => {
      if (state === 'stopped') return stopSession(session, ms);
      if (ms === undefined || stopped.has(session)) return;
      const body: Video['ProgressReport'] = { position_ms: ms, state: state === 'playing' ? 'playing' : 'paused' };
      void video.POST('/playback/sessions/{play_session_id}/progress', { params: { path: { play_session_id: session.id } }, body, keepalive: true }).catch(() => {});
    },
    [session],
  );
  usePosition(ref, session.resume_position_ms, report);
  const direct = session.mode === 'direct';
  const texts = direct ? session.subtitle_tracks.filter((t): t is typeof t & { url: string } => t.deliverable && !!t.url) : [];
  const on = texts.find((t) => t.default);
  const images = session.subtitle_tracks.filter((t) => t.image);
  const switchTo = (stream: number) => {
    const el = ref.current;
    const ms = el && el.currentTime > 0 ? Math.round(el.currentTime * 1000) : undefined;
    el?.pause();
    onAudio(stream, ms);
  };
  return (
    <>
      <video ref={ref} className="video" src={session.url} controls autoPlay>
        {texts.map((t) => (
          <SubtitleTrack key={t.key} track={t} on={t === on} />
        ))}
      </video>
      {direct && session.audio_tracks.length > 1 && (
        <p>
          <label>
            Audio{' '}
            <select disabled={switching} value={session.audio_tracks.find((t) => t.selected)?.stream ?? ''} onChange={(e) => switchTo(Number(e.target.value))}>
              {session.audio_tracks.map((t) => (
                <option key={t.stream} value={t.stream}>
                  {t.name}
                </option>
              ))}
            </select>
          </label>
        </p>
      )}
      {images.length > 0 && (
        <p className="hint">
          Not shown in the browser:{' '}
          {images.map((t, i) => (
            <span key={t.key}>
              {i > 0 && ', '}
              <Name>{t.name}</Name>
            </span>
          ))}
          . The CueMark app shows these subtitles.
        </p>
      )}
    </>
  );
}

type Item = Video['ItemDetail'];

/** Watched or where to resume, with the switch between watched and not. */
function PlayedState({ item }: { item: Item }) {
  const [data, setData] = useState(item.user_data);
  const mark = useAction(async (played: boolean) => {
    const params = { params: { path: { item_id: item.id } } };
    setData(unwrap(played ? await video.PUT('/items/{item_id}/played', params) : await video.DELETE('/items/{item_id}/played', params)));
  });
  return (
    <p>
      {data.played ? <Badge tone="ok">watched</Badge> : data.position_ms > 0 && <>Resume at {clock(data.position_ms)} </>}{' '}
      <button type="button" className="link" disabled={mark.busy} onClick={() => void mark.run(!data.played)}>
        {data.played ? 'Mark unwatched' : 'Mark watched'}
      </button>
      <ErrorNote error={mark.error} />
    </p>
  );
}

/** A video item's player: a play session, started from the item's resume position. */
export function VideoPlayer({ item }: { item: Item }) {
  const [session, setSession] = useState<Session>();
  const start = useAction(async (pick?: Pick<Video['PlaySessionRequest'], 'media_file_id' | 'audio_stream' | 'start_position_ms'>) => {
    const s = unwrap(await video.POST('/playback/sessions', { body: { item_id: item.id, capabilities: browserPlays, ...pick } }));
    if (s.mode !== 'direct' && !hlsBuiltIn()) stopSession(s);
    return s;
  });
  // One create at a time, so no session is made that the page would not
  // show; one that comes back after the page went is stopped at once.
  const pending = useRef(false);
  const gone = useRef(false);
  useEffect(() => {
    gone.current = false;
    return () => {
      gone.current = true;
    };
  }, []);
  const play = (pick?: Parameters<typeof start.run>[0]) => {
    pending.current = true;
    void start.run(pick).then((s) => {
      pending.current = false;
      if (s && gone.current) stopSession(s);
      else setSession(s);
    });
  };
  // The old session is stopped first, with its position: creating the new
  // one ends it on the server, which would lose that position. If the new
  // one fails, the page is back at Play, which resumes from there.
  const switchAudio = (old: Session, stream: number, ms: number | undefined) => {
    if (pending.current) return;
    stopSession(old, ms);
    play({ media_file_id: old.media_file_id, audio_stream: stream, start_position_ms: ms });
  };
  let player;
  if (!session) {
    player = (
      <>
        <ErrorNote error={start.error} />
        <button type="button" className="secondary" disabled={start.busy} onClick={() => play()}>
          Play
        </button>
      </>
    );
  } else if (session.mode !== 'direct' && !hlsBuiltIn()) {
    player = (
      <p className="notice notice-info" role="status">
        This file needs converting, which this browser cannot play without extra software. Safari can, and so can the CueMark app.
      </p>
    );
  } else {
    player = <SessionVideo key={session.id} session={session} switching={start.busy} onAudio={(stream, ms) => switchAudio(session, stream, ms)} />;
  }
  return (
    <>
      <PlayedState item={item} />
      {player}
    </>
  );
}
