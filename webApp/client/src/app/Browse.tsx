import type { ReactNode } from 'react';
import { api, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, ErrorNote, Loading, Name, NotAvailable, Page, ResourceTable, Section, Table } from '../components/ui';
import { playLength } from '../format';
import { useLoad, usePaged, type Load } from '../hooks';
import { Link } from '../router';
import { Artwork, audioArt, videoArt } from './Artwork';
import { Sharing } from './Sharing';

// The APIs' largest pages: fewer requests for a long list.
const audioPage = 100;
const videoPage = 200;

const at = (cursor: string | undefined) => (cursor ? { cursor } : {});

/** The usual states of a single read: off on this server, loading, failed. */
export function Loaded<T>({ load, what, children }: { load: Load<T>; what: string; children: (data: T) => ReactNode }) {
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
 * The account's music or audiobook libraries, when it has more than one.
 * It only narrows the list below, so a failed read just leaves it out.
 */
function AudioLibraries({ base, current }: { base: string; current?: string }) {
  const libs = useLoad(async () => unwrap(await api.GET('/libraries')));
  const ids = libs.data?.libraries.map((l) => l.id) ?? [];
  if (ids.length < 2) return null;
  return (
    <nav aria-label="Libraries">
      <ul className="inline-list">
        <li>{current ? <Link to={base}>All libraries</Link> : 'All libraries'}</li>
        {ids.map((id) => (
          <li key={id}>
            {id === current ? (
              <Name>{id}</Name>
            ) : (
              <Link to={`${base}/libraries/${encodeURIComponent(id)}`}>
                <Name>{id}</Name>
              </Link>
            )}
          </li>
        ))}
      </ul>
    </nav>
  );
}

/** A title cell: the small picture, then the link. */
function Titled({ src, to, children }: { src: string | undefined; to: string; children: string }) {
  return (
    <td>
      <span className="titled">
        <Artwork src={src} size="thumb" />
        <Link to={to}>
          <Name>{children}</Name>
        </Link>
      </span>
    </td>
  );
}

export const albumPath = (id: string) => `/music/albums/${encodeURIComponent(id)}`;
export const artistPath = (id: string) => `/music/artists/${encodeURIComponent(id)}`;

function AlbumRow({ a }: { a: Schemas['Album'] }) {
  return (
    <tr>
      <Titled src={audioArt(a.artwork_hash, 'thumb')} to={albumPath(a.id)}>
        {a.title}
      </Titled>
      <td>
        <Link to={artistPath(a.album_artist.id)}>
          <Name>{a.album_artist.name}</Name>
        </Link>
      </td>
      <td className="num">{a.year ?? ''}</td>
      <td className="num">{a.track_count}</td>
    </tr>
  );
}

const albumHead = ['Album', 'Artist', 'Year', 'Tracks'];

export function Albums({ library }: { library?: string }) {
  const albums = usePaged(
    async (cursor) => unwrap(await api.GET('/albums', { params: { query: { ...(library ? { library } : {}), ...at(cursor), limit: audioPage } } })),
    (p) => p.albums,
    [library],
  );
  return (
    <Page title="Music">
      <AudioLibraries base="/music" current={library} />
      <Section title="Albums">
        <ResourceTable list={albums} what="Music" caption="Albums" head={albumHead} empty="No music yet.">
          {(a) => <AlbumRow key={a.id} a={a} />}
        </ResourceTable>
      </Section>
      {library && <Sharing libraryId={library} resource={{ kind: 'library', id: library }} />}
    </Page>
  );
}

export function Artist({ id }: { id: string }) {
  const artist = useLoad(async () => unwrap(await api.GET('/artists/{id}', { params: { path: { id } } })), [id]);
  const d = artist.data;
  return (
    <Page title={d ? <Name>{d.artist.name}</Name> : 'Artist'}>
      <p>
        <Link to="/music">All albums</Link>
      </p>
      <Loaded load={artist} what="Music">
        {(a) => (
          <>
            <Artwork src={audioArt(a.artist.artwork_hash, 'cover')} size="cover" alt={`Picture of ${a.artist.name}`} />
            <Section title="Albums">
              <Table caption="Albums" head={albumHead} empty="No albums of their own.">
                {a.albums.map((x) => (
                  <AlbumRow key={x.id} a={x} />
                ))}
              </Table>
            </Section>
            {a.appears_on.length > 0 && (
              <Section title="Appears on">
                <Table caption="Appears on" head={albumHead}>
                  {a.appears_on.map((x) => (
                    <AlbumRow key={x.id} a={x} />
                  ))}
                </Table>
              </Section>
            )}
          </>
        )}
      </Loaded>
    </Page>
  );
}

export function Books({ library }: { library?: string }) {
  const books = usePaged(
    async (cursor) => unwrap(await api.GET('/books', { params: { query: { ...(library ? { library } : {}), ...at(cursor), limit: audioPage } } })),
    (p) => p.books,
    [library],
  );
  return (
    <Page title="Audiobooks">
      <AudioLibraries base="/audiobooks" current={library} />
      <Section title="Books">
        <ResourceTable list={books} what="Audiobooks" caption="Audiobooks" head={['Title', 'Author', 'Length']} empty="No audiobooks yet.">
          {(b) => (
            <tr key={b.id}>
              <Titled src={audioArt(b.artwork_hash, 'thumb')} to={`/audiobooks/${encodeURIComponent(b.id)}`}>
                {b.title}
              </Titled>
              <td>
                <Name>{b.author}</Name>
              </td>
              <td className="num">{playLength(b.duration_ms)}</td>
            </tr>
          )}
        </ResourceTable>
      </Section>
      {library && <Sharing libraryId={library} resource={{ kind: 'library', id: library }} />}
    </Page>
  );
}

export function Shows() {
  const shows = usePaged(async (cursor) => unwrap(await api.GET('/shows', { params: { query: { ...at(cursor), limit: audioPage } } })), (p) => p.shows);
  return (
    <Page title="Podcasts">
      <Section title="Shows">
        <ResourceTable list={shows} what="Podcasts" caption="Podcast shows" head={['Show', 'Publisher']} empty="No podcasts yet.">
          {(s) => (
            <tr key={s.id}>
              <Titled src={audioArt(s.artwork_hash, 'thumb')} to={`/podcasts/${encodeURIComponent(s.id)}`}>
                {s.title}
              </Titled>
              <td>
                <Name>{s.publisher}</Name> {s.followed && <Badge tone="info">following</Badge>}
              </td>
            </tr>
          )}
        </ResourceTable>
      </Section>
    </Page>
  );
}

type Item = Video['ItemSummary'];
export const containers: Item['kind'][] = ['series', 'season', 'channel'];

function itemLabel(i: Item): string {
  if (i.kind === 'episode' && i.index_number !== undefined) return `${i.season_number !== undefined ? `S${i.season_number} ` : ''}${i.index_number}. ${i.title}`;
  return i.title;
}

function ItemRow({ i }: { i: Item }) {
  return (
    <tr>
      <Titled src={videoArt(i.artwork, 'thumb')} to={`/video/items/${encodeURIComponent(i.id)}`}>
        {itemLabel(i)}
      </Titled>
      <td className="num">{i.year ?? ''}</td>
      <td>
        {containers.includes(i.kind) ? `${i.child_count} inside` : i.runtime_ms ? playLength(i.runtime_ms) : ''} {i.user_data.played ? <Badge tone="ok">watched</Badge> : i.user_data.position_ms > 0 && <Badge tone="info">started</Badge>}
      </td>
    </tr>
  );
}

const itemHead = ['Title', 'Year', 'Length'];

/** Seasons of a series, episodes of a season, videos of a channel. */
export function Children({ id, caption }: { id: string; caption: string }) {
  const children = usePaged(
    async (cursor) => unwrap(await video.GET('/items/{item_id}/children', { params: { path: { item_id: id }, query: { cursor, limit: videoPage } } })),
    (p) => p.items,
    [id],
  );
  return (
    <ResourceTable list={children} caption={caption} head={itemHead} empty="Nothing inside yet.">
      {(i) => <ItemRow key={i.id} i={i} />}
    </ResourceTable>
  );
}

/** Every episode of a series, by season and number. */
export function SeriesEpisodes({ id }: { id: string }) {
  const episodes = usePaged(
    async (cursor) => unwrap(await video.GET('/items/{item_id}/episodes', { params: { path: { item_id: id }, query: { cursor, limit: videoPage } } })),
    (p) => p.items,
    [id],
  );
  return (
    <ResourceTable list={episodes} caption="All episodes" head={itemHead} empty="No episodes yet.">
      {(i) => <ItemRow key={i.id} i={i} />}
    </ResourceTable>
  );
}

export function VideoLibrary({ id }: { id: string }) {
  const items = usePaged(
    async (cursor) => unwrap(await video.GET('/items', { params: { query: { library_id: id, kind: ['movie', 'series', 'channel', 'video'], cursor, limit: videoPage } } })),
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
      <Sharing libraryId={id} resource={{ kind: 'library', id }} />
    </Page>
  );
}

export function VideoLibraries() {
  const libraries = usePaged(async (cursor) => unwrap(await video.GET('/libraries', { params: { query: { cursor, limit: videoPage } } })), (p) => p.items);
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
