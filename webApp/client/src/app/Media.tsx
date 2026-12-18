import { useEffect, useRef, useState, type ReactNode } from 'react';
import { api, keepSessionFresh, refreshSession, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, ErrorNote, Loading, Name, NotAvailable, Page, Section, Table } from '../components/ui';
import { useAction, useLoad, type Load } from '../hooks';
import { Link } from '../router';

function length(ms: number): string {
  const s = Math.round(ms / 1000);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  return h > 0 ? `${h} h ${m} min` : `${m}:${String(s % 60).padStart(2, '0')}`;
}

/** The usual states of a list: off on this server, loading, failed. */
function Loaded<T>({ load, what, children }: { load: Load<T>; what: string; children: (data: T) => ReactNode }) {
  if (load.notAvailable) return <NotAvailable what={what} />;
  return (
    <>
      <ErrorNote error={load.error} onRetry={load.reload} />
      {load.loading && !load.data && <Loading />}
      {load.data !== undefined && children(load.data)}
    </>
  );
}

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
      void refreshSession().then((ok) => {
        if (!ok || ref.current !== el) return;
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

export function Music({ albumId }: { albumId?: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const albums = useLoad(async () => (albumId ? undefined : unwrap(await api.GET('/albums', { params: { query: { sort: 'title', limit: 100 } } }))), [albumId]);
  const album = useLoad(async () => (albumId ? unwrap(await api.GET('/albums/{id}', { params: { path: { id: albumId } } })) : undefined), [albumId]);
  if (albumId) {
    return (
      <Page title={album.data ? <Name>{album.data.album.title}</Name> : 'Album'}>
        <p>
          <Link to="/music">All albums</Link>
        </p>
        <Loaded load={album} what="Music">
          {(a) =>
            a && (
              <Section title={`${a.album.album_artist.name}${a.album.year ? `, ${a.album.year}` : ''}`}>
                <Table caption="Tracks" head={['#', 'Title', 'Length', '']} empty="This album has no tracks.">
                  {a.tracks.map((t) => (
                    <tr key={t.id}>
                      <td className="num">{t.track_number || ''}</td>
                      <td>
                        <Name>{t.title}</Name>
                      </td>
                      <td className="num">{length(t.duration_ms)}</td>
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
            )
          }
        </Loaded>
        {playing && <Player {...playing} />}
      </Page>
    );
  }
  return (
    <Page title="Music">
      <Loaded load={albums} what="Music">
        {(p) =>
          p && (
            <Section title="Albums">
              <Table caption="Albums" head={['Album', 'Artist', 'Year', 'Tracks']} empty="No music yet.">
                {p.albums.map((a) => (
                  <tr key={a.id}>
                    <td>
                      <Link to={`/music/albums/${encodeURIComponent(a.id)}`}>
                        <Name>{a.title}</Name>
                      </Link>
                    </td>
                    <td>
                      <Name>{a.album_artist.name}</Name>
                    </td>
                    <td className="num">{a.year ?? ''}</td>
                    <td className="num">{a.track_count}</td>
                  </tr>
                ))}
              </Table>
              {p.next_cursor && <p className="muted small">Showing the first 100 albums.</p>}
            </Section>
          )
        }
      </Loaded>
    </Page>
  );
}

export function Audiobooks({ bookId }: { bookId?: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const books = useLoad(async () => (bookId ? undefined : unwrap(await api.GET('/books', { params: { query: { limit: 100 } } }))), [bookId]);
  const book = useLoad(async () => (bookId ? unwrap(await api.GET('/books/{id}', { params: { path: { id: bookId } } })) : undefined), [bookId]);
  if (bookId) {
    return (
      <Page title={book.data ? <Name>{book.data.title}</Name> : 'Audiobook'}>
        <p>
          <Link to="/audiobooks">All audiobooks</Link>
        </p>
        <Loaded load={book} what="Audiobooks">
          {(b) =>
            b && (
              <Section title={[b.author, b.narrator && `read by ${b.narrator}`].filter(Boolean).join(', ') || 'Parts'}>
                <Table caption="Parts" head={['Part', 'Length', '']} empty="This book has no audio.">
                  {(b.tracks ?? []).map((t, i) => (
                    <tr key={t.id}>
                      <td>Part {(t.index ?? i) + 1}</td>
                      <td className="num">{length(t.duration_ms)}</td>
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
            )
          }
        </Loaded>
        {playing && <Player {...playing} />}
      </Page>
    );
  }
  return (
    <Page title="Audiobooks">
      <Loaded load={books} what="Audiobooks">
        {(p) =>
          p && (
            <Section title="Books">
              <Table caption="Audiobooks" head={['Title', 'Author', 'Length']} empty="No audiobooks yet.">
                {p.books.map((b) => (
                  <tr key={b.id}>
                    <td>
                      <Link to={`/audiobooks/${encodeURIComponent(b.id)}`}>
                        <Name>{b.title}</Name>
                      </Link>
                    </td>
                    <td>
                      <Name>{b.author}</Name>
                    </td>
                    <td className="num">{length(b.duration_ms)}</td>
                  </tr>
                ))}
              </Table>
              {p.next_cursor && <p className="muted small">Showing the first 100 books.</p>}
            </Section>
          )
        }
      </Loaded>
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

export function PodcastShows({ showId }: { showId?: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const shows = useLoad(async () => (showId ? undefined : unwrap(await api.GET('/shows', { params: { query: { limit: 100 } } }))), [showId]);
  const show = useLoad(
    async () =>
      showId
        ? {
            show: unwrap(await api.GET('/shows/{id}', { params: { path: { id: showId } } })),
            page: unwrap(await api.GET('/shows/{id}/episodes', { params: { path: { id: showId }, query: { limit: 100 } } })),
          }
        : undefined,
    [showId],
  );
  if (showId) {
    return (
      <Page title={show.data ? <Name>{show.data.show.title}</Name> : 'Podcast'}>
        <p>
          <Link to="/podcasts">All podcasts</Link>
        </p>
        <Loaded load={show} what="Podcasts">
          {(d) =>
            d && (
              <Section title="Episodes">
                <Table caption="Episodes, newest first" head={['Episode', 'Published', 'Length', '']} empty="No episodes yet.">
                  {d.page.episodes.map((e) => (
                    <tr key={e.id}>
                      <td>
                        <Name>{e.title}</Name>
                        <div className="muted small mono">{e.id}</div>
                      </td>
                      <td>{e.published_at.slice(0, 10)}</td>
                      <td className="num">{e.duration_ms ? length(e.duration_ms) : ''}</td>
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
                  ))}
                </Table>
                {d.page.next_cursor && <p className="muted small">Showing the newest 100 episodes.</p>}
              </Section>
            )
          }
        </Loaded>
        {playing && <Player {...playing} />}
      </Page>
    );
  }
  return (
    <Page title="Podcasts">
      <Loaded load={shows} what="Podcasts">
        {(p) =>
          p && (
            <Section title="Shows">
              <Table caption="Podcast shows" head={['Show', 'Publisher']} empty="No podcasts yet.">
                {p.shows.map((s) => (
                  <tr key={s.id}>
                    <td>
                      <Link to={`/podcasts/${encodeURIComponent(s.id)}`}>
                        <Name>{s.title}</Name>
                      </Link>{' '}
                      {s.followed && <Badge tone="info">following</Badge>}
                    </td>
                    <td>
                      <Name>{s.publisher}</Name>
                    </td>
                  </tr>
                ))}
              </Table>
            </Section>
          )
        }
      </Loaded>
    </Page>
  );
}

type Item = Video['ItemSummary'];
const containers: Item['kind'][] = ['series', 'season', 'channel'];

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

function itemLabel(i: Item): string {
  if (i.kind === 'episode' && i.index_number !== undefined) return `${i.index_number}. ${i.title}`;
  return i.title;
}

export function Videos({ libraryId, itemId }: { libraryId?: string; itemId?: string }) {
  const libraries = useLoad(async () => (libraryId || itemId ? undefined : unwrap(await video.GET('/libraries', { params: { query: { limit: 200 } } }))), [libraryId, itemId]);
  const items = useLoad(async () => (libraryId ? unwrap(await video.GET('/items', { params: { query: { library_id: libraryId, kind: ['movie', 'series', 'channel', 'video'], sort: 'title', limit: 200 } } })) : undefined), [libraryId]);
  const item = useLoad(
    async () =>
      itemId
        ? {
            item: unwrap(await video.GET('/items/{item_id}', { params: { path: { item_id: itemId } } })),
            children: unwrap(await video.GET('/items/{item_id}/children', { params: { path: { item_id: itemId }, query: { limit: 200 } } })),
          }
        : undefined,
    [itemId],
  );
  const list = (rows: Item[], empty: string) => (
    <Table caption="Videos" head={['Title', 'Year', '']} empty={empty}>
      {rows.map((i) => (
        <tr key={i.id}>
          <td>
            <Link to={`/video/items/${encodeURIComponent(i.id)}`}>
              <Name>{itemLabel(i)}</Name>
            </Link>{' '}
            {i.user_data.played && <Badge tone="ok">watched</Badge>}
          </td>
          <td className="num">{i.year ?? ''}</td>
          <td>{containers.includes(i.kind) ? `${i.child_count} inside` : i.runtime_ms ? length(i.runtime_ms) : ''}</td>
        </tr>
      ))}
    </Table>
  );
  if (itemId) {
    return (
      <Page title={item.data ? <Name>{item.data.item.title}</Name> : 'Video'}>
        <p>
          <Link to={item.data?.item.parent_id ? `/video/items/${encodeURIComponent(item.data.item.parent_id)}` : item.data ? `/video/libraries/${encodeURIComponent(item.data.item.library_id)}` : '/video'}>Back</Link>
        </p>
        <Loaded load={item} what="Video">
          {(d) =>
            d &&
            (containers.includes(d.item.kind) ? (
              <Section title="Inside">{list(d.children.items, 'Nothing inside yet.')}</Section>
            ) : (
              <Section title="Watch">
                <VideoPlayer key={d.item.id} item={d.item} />
              </Section>
            ))
          }
        </Loaded>
      </Page>
    );
  }
  if (libraryId) {
    return (
      <Page title="Video">
        <p>
          <Link to="/video">All libraries</Link>
        </p>
        <Loaded load={items} what="Video">{(p) => p && <Section title="Titles">{list(p.items, 'This library is empty.')}</Section>}</Loaded>
      </Page>
    );
  }
  return (
    <Page title="Video">
      <Loaded load={libraries} what="Video">
        {(p) =>
          p && (
            <Section title="Libraries">
              <Table caption="Video libraries" head={['Library', 'Kind']} empty="You have no video libraries. An admin grants them.">
                {p.items.map((l) => (
                  <tr key={l.id}>
                    <td>
                      <Link to={`/video/libraries/${encodeURIComponent(l.id)}`}>
                        <Name>{l.name}</Name>
                      </Link>
                    </td>
                    <td>{l.kind}</td>
                  </tr>
                ))}
              </Table>
            </Section>
          )
        }
      </Loaded>
    </Page>
  );
}
