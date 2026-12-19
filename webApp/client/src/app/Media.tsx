import { useState } from 'react';
import { api, unwrap, video, type Schemas } from '../api/client';
import { Badge, Name, Page, ResourceTable, Section, Table } from '../components/ui';
import { playLength } from '../format';
import { useLoad, usePaged } from '../hooks';
import { Link } from '../router';
import { Artwork, audioArt, videoArt } from './Artwork';
import { Children, Loaded, SeriesEpisodes, artistPath, containers } from './Browse';
import { Sharing } from './Sharing';
import { AudioPlayer, BookPlace, bookResume, episodeResume, VideoPlayer, type Playing } from './Player';

/** What a share of a title names: the top-level thing, never an episode or an extra. */
const isTitle = (i: { kind: string; parent_id?: string | null }) => !i.parent_id && titleKinds.includes(i.kind);
const titleKinds = ['movie', 'series', 'channel', 'video'];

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
      {album.data && <Sharing libraryId={album.data.album.library_id} resource={{ kind: 'title', id: album.data.album.id }} what={album.data.album.title} />}
      {playing && <AudioPlayer {...playing} />}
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
            <BookPlace bookId={b.id} tracks={b.tracks ?? []} />
            <Table caption="Parts" head={['Part', 'Length', '']} empty="This book has no audio.">
              {(b.tracks ?? []).map((t, i, all) => (
                <tr key={t.id}>
                  <td>Part {(t.index ?? i) + 1}</td>
                  <td className="num">{playLength(t.duration_ms)}</td>
                  <td>
                    {t.available ? (
                      <button type="button" className="secondary" onClick={() => setPlaying({ src: `/v1/tracks/${encodeURIComponent(t.id)}/audio`, title: `${b.title}, part ${(t.index ?? i) + 1}`, resume: bookResume(b.id, t, all[i + 1]?.available ? all[i + 1] : undefined) })}>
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
      {book.data && <Sharing libraryId={book.data.library_id} resource={{ kind: 'title', id: book.data.id }} what={book.data.title} />}
      {playing && <AudioPlayer {...playing} />}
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
                    </span>{' '}
                    {e.completed && <Badge tone="ok">played</Badge>}
                    <div className="muted small mono">{e.id}</div>
                  </td>
                  <td>{e.published_at.slice(0, 10)}</td>
                  <td className="num">{e.duration_ms ? playLength(e.duration_ms) : ''}</td>
                  <td>
                    {e.availability === 'available' ? (
                      <button type="button" className="secondary" onClick={() => setPlaying({ src: `/v1/episodes/${encodeURIComponent(e.id)}/audio`, title: e.title, resume: episodeResume(e) })}>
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
      {show.data && <Sharing libraryId={show.data.library_id} resource={{ kind: 'title', id: show.data.id }} what={show.data.title} />}
      {playing && <AudioPlayer {...playing} />}
    </Page>
  );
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
      {d && isTitle(d) && <Sharing libraryId={d.library_id} resource={{ kind: 'title', id: d.id }} what={d.title} />}
    </Page>
  );
}
