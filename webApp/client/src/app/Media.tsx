import { useEffect, useRef, useState, type ReactNode } from 'react';
import { api, keepSessionFresh, refreshSession, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, ErrorNote, Loading, Name, NotAvailable, Page, ResourceTable, Section, Table } from '../components/ui';
import { useAction, useLoad, usePaged, type Load } from '../hooks';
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

export function Music({ albumId }: { albumId?: string }) {
  return albumId ? <Album id={albumId} /> : <Albums />;
}

function Album({ id }: { id: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const album = useLoad(async () => unwrap(await api.GET('/albums/{id}', { params: { path: { id } } })), [id]);
  return (
    <Page title={album.data ? <Name>{album.data.album.title}</Name> : 'Album'}>
      <p>
        <Link to="/music">All albums</Link>
      </p>
      <Loaded load={album} what="Music">
        {(a) => (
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
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

function Albums() {
  const albums = usePaged(
    async (cursor) => unwrap(await api.GET('/albums', { params: { query: { sort: 'title', ...(cursor ? { cursor } : {}), limit: 100 } } })),
    (p) => p.albums,
  );
  return (
    <Page title="Music">
      <Section title="Albums">
        <ResourceTable list={albums} what="Music" caption="Albums" head={['Album', 'Artist', 'Year', 'Tracks']} empty="No music yet.">
          {(a) => (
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
          )}
        </ResourceTable>
      </Section>
    </Page>
  );
}

export function Audiobooks({ bookId }: { bookId?: string }) {
  return bookId ? <Book id={bookId} /> : <Books />;
}

function Book({ id }: { id: string }) {
  const [playing, setPlaying] = useState<Playing>();
  const book = useLoad(async () => unwrap(await api.GET('/books/{id}', { params: { path: { id } } })), [id]);
  return (
    <Page title={book.data ? <Name>{book.data.title}</Name> : 'Audiobook'}>
      <p>
        <Link to="/audiobooks">All audiobooks</Link>
      </p>
      <Loaded load={book} what="Audiobooks">
        {(b) => (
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
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

function Books() {
  const books = usePaged(
    async (cursor) => unwrap(await api.GET('/books', { params: { query: { ...(cursor ? { cursor } : {}), limit: 100 } } })),
    (p) => p.books,
  );
  return (
    <Page title="Audiobooks">
      <Section title="Books">
        <ResourceTable list={books} what="Audiobooks" caption="Audiobooks" head={['Title', 'Author', 'Length']} empty="No audiobooks yet.">
          {(b) => (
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
          )}
        </ResourceTable>
      </Section>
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
  return showId ? <Show id={showId} /> : <Shows />;
}

function Show({ id }: { id: string }) {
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
        {() => (
          <Section title="Episodes">
            <ResourceTable list={episodes} caption="Episodes, newest first" head={['Episode', 'Published', 'Length', '']} empty="No episodes yet.">
              {(e) => (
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
              )}
            </ResourceTable>
          </Section>
        )}
      </Loaded>
      {playing && <Player {...playing} />}
    </Page>
  );
}

function Shows() {
  const shows = usePaged(
    async (cursor) => unwrap(await api.GET('/shows', { params: { query: { ...(cursor ? { cursor } : {}), limit: 100 } } })),
    (p) => p.shows,
  );
  return (
    <Page title="Podcasts">
      <Section title="Shows">
        <ResourceTable list={shows} what="Podcasts" caption="Podcast shows" head={['Show', 'Publisher']} empty="No podcasts yet.">
          {(s) => (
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
          )}
        </ResourceTable>
      </Section>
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
  if (itemId) return <VideoItem id={itemId} />;
  if (libraryId) return <VideoLibrary id={libraryId} />;
  return <VideoLibraries />;
}

function ItemRow({ i }: { i: Item }) {
  return (
    <tr>
      <td>
        <Link to={`/video/items/${encodeURIComponent(i.id)}`}>
          <Name>{itemLabel(i)}</Name>
        </Link>{' '}
        {i.user_data.played && <Badge tone="ok">watched</Badge>}
      </td>
      <td className="num">{i.year ?? ''}</td>
      <td>{containers.includes(i.kind) ? `${i.child_count} inside` : i.runtime_ms ? length(i.runtime_ms) : ''}</td>
    </tr>
  );
}

const itemHead = ['Title', 'Year', ''];

function Children({ id }: { id: string }) {
  const children = usePaged(
    async (cursor) => unwrap(await video.GET('/items/{item_id}/children', { params: { path: { item_id: id }, query: { cursor, limit: 200 } } })),
    (p) => p.items,
    [id],
  );
  return (
    <ResourceTable list={children} caption="Videos" head={itemHead} empty="Nothing inside yet.">
      {(i) => <ItemRow key={i.id} i={i} />}
    </ResourceTable>
  );
}

function VideoItem({ id }: { id: string }) {
  const item = useLoad(async () => unwrap(await video.GET('/items/{item_id}', { params: { path: { item_id: id } } })), [id]);
  const d = item.data;
  return (
    <Page title={d ? <Name>{d.title}</Name> : 'Video'}>
      <p>
        <Link to={d?.parent_id ? `/video/items/${encodeURIComponent(d.parent_id)}` : d ? `/video/libraries/${encodeURIComponent(d.library_id)}` : '/video'}>Back</Link>
      </p>
      <Loaded load={item} what="Video">
        {(i) =>
          containers.includes(i.kind) ? (
            <Section title="Inside">
              <Children id={i.id} />
            </Section>
          ) : (
            <Section title="Watch">
              <VideoPlayer key={i.id} item={i} />
            </Section>
          )
        }
      </Loaded>
    </Page>
  );
}

function VideoLibrary({ id }: { id: string }) {
  const items = usePaged(
    async (cursor) => unwrap(await video.GET('/items', { params: { query: { library_id: id, kind: ['movie', 'series', 'channel', 'video'], sort: 'title', cursor, limit: 200 } } })),
    (p) => p.items,
    [id],
  );
  return (
    <Page title="Video">
      <p>
        <Link to="/video">All libraries</Link>
      </p>
      <Section title="Titles">
        <ResourceTable list={items} caption="Videos" head={itemHead} empty="This library is empty.">
          {(i) => <ItemRow key={i.id} i={i} />}
        </ResourceTable>
      </Section>
    </Page>
  );
}

function VideoLibraries() {
  const libraries = usePaged(
    async (cursor) => unwrap(await video.GET('/libraries', { params: { query: { cursor, limit: 200 } } })),
    (p) => p.items,
  );
  return (
    <Page title="Video">
      <Section title="Libraries">
        <ResourceTable list={libraries} caption="Video libraries" head={['Library', 'Kind']} empty="You have no video libraries. An admin grants them.">
          {(l) => (
            <tr key={l.id}>
              <td>
                <Link to={`/video/libraries/${encodeURIComponent(l.id)}`}>
                  <Name>{l.name}</Name>
                </Link>
              </td>
              <td>{l.kind}</td>
            </tr>
          )}
        </ResourceTable>
      </Section>
    </Page>
  );
}
