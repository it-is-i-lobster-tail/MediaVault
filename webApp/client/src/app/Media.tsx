import { useEffect, useRef, useState } from 'react';
import { api, keepSessionFresh, refreshSession, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, ErrorNote, Name, Page, ResourceTable, Section, Table } from '../components/ui';
import { playLength } from '../format';
import { useAction, useLoad, usePaged } from '../hooks';
import { Link } from '../router';
import { Artwork, audioArt, videoArt } from './Artwork';
import { Children, Loaded, SeriesEpisodes, artistPath, containers } from './Browse';

/**
 * The browser's own player. The request carries no header a script could
 * add, so the server takes this page's session cookie for it: the cookie is
 * kept fresh while it plays, and a load that failed (a token that expired
 * anyway, say after the computer slept) is retried once after a refresh,
 * from where it stopped.
 */
function Player({ src, title }: { src: string; title: string }) {
  const ref = useRef<HTMLAudioElement>(null);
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
  }, [src]);
  return (
    <div className="player" role="region" aria-label={`Playing ${title}`}>
      <p>
        <Name>{title}</Name>
      </p>
      <audio ref={ref} key={src} src={src} controls autoPlay preload="metadata" />
    </div>
  );
}

interface Playing {
  src: string;
  title: string;
}

export function Album({ id }: { id: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const album = useLoad(async () => unwrap(await api.GET('/albums/{id}', { params: { path: { id } } })), [id]);
  return (
    <Page title={album.data ? <Name>{album.data.album.title}</Name> : 'Album'}>
      <p>
        <Link to="/music">All albums</Link>
      </p>
      <Loaded load={album} what="Music">
        {(a) => (
          <Section title="Tracks">
            <div className="item-head">
              <Artwork src={audioArt(a.album.artwork_hash, 'cover')} size="cover" alt={`Cover of ${a.album.title}`} />
              <p>
                <Link to={artistPath(a.album.album_artist.id)}>
                  <Name>{a.album.album_artist.name}</Name>
                </Link>
                {a.album.year ? `, ${a.album.year}` : ''}
              </p>
            </div>
            <Table caption="Tracks" head={['#', 'Title', 'Length', '']} empty="This album has no tracks.">
              {a.tracks.map((t) => (
                <tr key={t.id}>
                  <td className="num">{t.track_number || ''}</td>
                  <td>
                    <Name>{t.title}</Name>
                  </td>
                  <td className="num">{playLength(t.duration_ms)}</td>
                  <td>
                    {t.available ? (
                      <button type="button" className="secondary" onClick={() => setPlaying({ src: `/v1/music/tracks/${encodeURIComponent(t.id)}/audio`, title: t.title })}>
                        Play
                      </button>
                    ) : (
                      <Badge tone="warn">file missing</Badge>
                    )}
                  </td>
                </tr>
              ))}
            </Table>
          </Section>
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

export function Book({ id }: { id: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const book = useLoad(async () => unwrap(await api.GET('/books/{id}', { params: { path: { id } } })), [id]);
  return (
    <Page title={book.data ? <Name>{book.data.title}</Name> : 'Audiobook'}>
      <p>
        <Link to="/audiobooks">All audiobooks</Link>
      </p>
      <Loaded load={book} what="Audiobooks">
        {(b) => (
          <Section title="Parts">
            <div className="item-head">
              <Artwork src={audioArt(b.artwork_hash, 'cover')} size="cover" alt={`Cover of ${b.title}`} />
              <p>
                <Name>{[b.author, b.narrator && `read by ${b.narrator}`].filter(Boolean).join(', ')}</Name>
              </p>
            </div>
            <Table caption="Parts" head={['Part', 'Length', '']} empty="This book has no audio.">
              {(b.tracks ?? []).map((t, i) => (
                <tr key={t.id}>
                  <td>Part {(t.index ?? i) + 1}</td>
                  <td className="num">{playLength(t.duration_ms)}</td>
                  <td>
                    {t.available ? (
                      <button type="button" className="secondary" onClick={() => setPlaying({ src: `/v1/tracks/${encodeURIComponent(t.id)}/audio`, title: `${b.title}, part ${(t.index ?? i) + 1}` })}>
                        Play
                      </button>
                    ) : (
                      <Badge tone="warn">file missing</Badge>
                    )}
                  </td>
                </tr>
              ))}
            </Table>
          </Section>
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

const waiting: Record<Schemas['Episode']['availability'], string> = {
  available: '',
  pending: 'not fetched yet',
  blocked: 'held back',
  unsupported: 'format not supported',
  missing_or_evicted: 'audio removed',
};

export function Show({ id }: { id: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const show = useLoad(async () => unwrap(await api.GET('/shows/{id}', { params: { path: { id } } })), [id]);
  const episodes = usePaged(
    async (cursor) => unwrap(await api.GET('/shows/{id}/episodes', { params: { path: { id }, query: { ...(cursor ? { cursor } : {}), limit: 100 } } })),
    (p) => p.episodes,
    [id],
  );
  return (
    <Page title={show.data ? <Name>{show.data.title}</Name> : 'Podcast'}>
      <p>
        <Link to="/podcasts">All podcasts</Link>
      </p>
      <Loaded load={show} what="Podcasts">
        {(sh) => (
          <Section title="Episodes">
            <div className="item-head">
              <Artwork src={audioArt(sh.artwork_hash, 'cover')} size="cover" alt={`Cover of ${sh.title}`} />
              <p>
                <Name>{sh.publisher}</Name>
              </p>
            </div>
            <ResourceTable list={episodes} caption="Episodes, newest first" head={['Episode', 'Published', 'Length', '']} empty="No episodes yet.">
              {(e) => (
                <tr key={e.id}>
                  <td>
                    <span className="titled">
                      <Artwork src={audioArt(e.artwork_hash, 'thumb')} size="thumb" />
                      <Name>{e.title}</Name>
                    </span>
                    <div className="muted small mono">{e.id}</div>
                  </td>
                  <td>{e.published_at.slice(0, 10)}</td>
                  <td className="num">{e.duration_ms ? playLength(e.duration_ms) : ''}</td>
                  <td>
                    {e.availability === 'available' ? (
                      <button type="button" className="secondary" onClick={() => setPlaying({ src: `/v1/episodes/${encodeURIComponent(e.id)}/audio`, title: e.title })}>
                        Play
                      </button>
                    ) : (
                      <Badge tone="warn">{waiting[e.availability]}</Badge>
                    )}
                  </td>
                </tr>
              )}
            </ResourceTable>
          </Section>
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

type Item = Video['ItemSummary'];

/** What a browser's own player can be trusted with, stated conservatively. */
const browserPlays: Video['Capabilities'] = { video_codecs: ['h264'], max_width: 1920, max_height: 1080, audio_codecs: ['aac'], max_audio_channels: 2, containers: ['mp4'] };

function hlsBuiltIn(): boolean {
  return document.createElement('video').canPlayType('application/vnd.apple.mpegurl') !== '';
}

function VideoPlayer({ item }: { item: Item }) {
  const start = useAction(async () => unwrap(await video.POST('/playback/sessions', { body: { item_id: item.id, capabilities: browserPlays } })));
  const [session, setSession] = useState<Video['PlaySession']>();
  if (!session) {
    return (
      <>
        <ErrorNote error={start.error} />
        <button type="button" className="secondary" disabled={start.busy} onClick={() => void start.run().then((s) => s && setSession(s))}>
          Play
        </button>
      </>
    );
  }
  if (session.mode !== 'direct' && !hlsBuiltIn()) {
    return (
      <p className="notice notice-info" role="status">
        This file needs converting, which this browser cannot play without extra software. Safari can, and so can the CueMark app.
      </p>
    );
  }
  return <video className="video" src={session.url} controls autoPlay />;
}

export function VideoItem({ id }: { id: string }) {
  const item = useLoad(async () => unwrap(await video.GET('/items/{item_id}', { params: { path: { item_id: id } } })), [id]);
  const d = item.data;
  return (
    <Page title={d ? <Name>{d.title}</Name> : 'Video'}>
      <p>
        <Link to={d?.parent_id ? `/video/items/${encodeURIComponent(d.parent_id)}` : d ? `/video/libraries/${encodeURIComponent(d.library_id)}` : '/video'}>Back</Link>
      </p>
      <Loaded load={item} what="Video">
        {(i) => (
          <>
            <div className="item-head">
              <Artwork src={videoArt(i.artwork, 'cover')} size="cover" alt={`Picture of ${i.title}`} />
              {i.overview && <p>{i.overview}</p>}
            </div>
            {i.kind === 'series' ? (
              <>
                <Section title="Seasons">
                  <Children id={i.id} caption="Seasons" />
                </Section>
                <Section title="Episodes">
                  <SeriesEpisodes id={i.id} />
                </Section>
              </>
            ) : containers.includes(i.kind) ? (
              <Section title={i.kind === 'season' ? 'Episodes' : 'Videos'}>
                <Children id={i.id} caption={i.kind === 'season' ? 'Episodes' : 'Videos'} />
              </Section>
            ) : (
              <Section title="Watch">
                <VideoPlayer key={i.id} item={i} />
              </Section>
            )}
          </>
        )}
      </Loaded>
    </Page>
  );
}
