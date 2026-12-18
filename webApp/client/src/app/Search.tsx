import { useEffect, useState } from 'react';
import { api, core, unwrap, video, type Core, type Schemas, type Video } from '../api/client';
import { ErrorNote, Field, Loading, Name, Page, Section } from '../components/ui';
import { useLoad } from '../hooks';
import { Link } from '../router';
import { Artwork, audioArt, videoArt } from './Artwork';
import { albumPath, artistPath } from './Browse';

/** How long typing must pause before a search is sent. */
export const searchDelay = 300;

interface Hit {
  key: string;
  title: string;
  to: string;
  art: string | undefined;
}

type Group = keyof typeof groupNames;
const groupNames = {
  movie: 'Movies',
  series: 'Series',
  season: 'Seasons',
  episode: 'Episodes',
  video: 'Videos',
  channel: 'Channels',
  extra: 'Extras',
  artist: 'Artists',
  album: 'Albums',
  music_track: 'Tracks',
  book: 'Audiobooks',
  show: 'Podcasts',
  podcast_episode: 'Podcast episodes',
};

type AudioScope = Schemas['SearchScope'];
const audioScopes: AudioScope[] = ['music', 'audiobooks', 'podcasts'];
// Only kinds these pages can open; genres and playlists have none here.
const musicKinds: Schemas['SearchKind'][] = ['artist', 'album', 'music_track'];

function audioHit(r: Schemas['CatalogItem']): [Group, Hit] | undefined {
  const at = (title: string, to: string, hash: string | null) => ({ key: `${r.kind}:${to}`, title, to, art: audioArt(hash, 'thumb') });
  switch (r.kind) {
    case 'artist':
      return ['artist', at(r.artist.name, artistPath(r.artist.id), r.artist.artwork_hash)];
    case 'album':
      return ['album', at(r.album.title, albumPath(r.album.id), r.album.artwork_hash)];
    case 'music_track':
      return ['music_track', { ...at(r.track.title, albumPath(r.track.album.id), r.track.artwork_hash), key: `track:${r.track.id}` }];
    case 'book':
      return ['book', at(r.book.title, `/audiobooks/${encodeURIComponent(r.book.id)}`, r.book.artwork_hash)];
    case 'show':
      return ['show', at(r.show.title, `/podcasts/${encodeURIComponent(r.show.id)}`, r.show.artwork_hash)];
    case 'episode':
      return ['podcast_episode', { ...at(r.episode.title, `/podcasts/${encodeURIComponent(r.episode.show_id)}`, r.episode.artwork_hash), key: `episode:${r.episode.id}` }];
    default:
      return undefined;
  }
}

const videoHit = (i: Video['ItemSummary']): [Group, Hit] => [i.kind, { key: i.id, title: i.title, to: `/video/items/${encodeURIComponent(i.id)}`, art: videoArt(i.artwork, 'thumb') }];

/** The searches this entry point offers: listed services whose search is not off here. */
function searchable(info: Core['ServerInfo']) {
  const on = (s: 'video' | AudioScope) => info.services.includes(s) && info.search[s]?.at !== 'off';
  return { video: on('video'), audio: audioScopes.filter(on) };
}

interface Found {
  groups: [Group, Hit[]][];
  error?: Error;
}

/**
 * Asks every offered search at once and keeps what answered; one that
 * failed is reported beside the rest. The query goes only in the requests.
 */
async function find(q: string, offered: ReturnType<typeof searchable>): Promise<Found> {
  const asks: Promise<[Group, Hit][]>[] = offered.audio.map(async (scope) => {
    const r = unwrap(
      await api.GET('/search', {
        params: { query: { q, scope, ...(scope === 'music' ? { kinds: musicKinds } : {}) } },
        querySerializer: { array: { style: 'form', explode: false } },
      }),
    );
    return r.results.flatMap((x) => {
      const h = audioHit(x);
      return h ? [h] : [];
    });
  });
  if (offered.video) asks.push(video.GET('/search', { params: { query: { q } } }).then((r) => unwrap(r).items.map(videoHit)));
  const settled = await Promise.allSettled(asks);
  const byGroup = new Map<Group, Hit[]>();
  let error: Error | undefined;
  for (const s of settled) {
    if (s.status === 'rejected') error ??= s.reason instanceof Error ? s.reason : new Error('search failed');
    else for (const [g, h] of s.value) byGroup.set(g, [...(byGroup.get(g) ?? []), h]);
  }
  if (error && byGroup.size === 0) throw error;
  const order = Object.keys(groupNames) as Group[];
  return { groups: order.flatMap((g) => (byGroup.has(g) ? [[g, byGroup.get(g)!] as [Group, Hit[]]] : [])), error };
}

/**
 * One box over every product. The text stays in this component's state:
 * never in the page address, history or a log.
 */
export function Search() {
  const [text, setText] = useState('');
  const [term, setTerm] = useState('');
  useEffect(() => {
    const t = setTimeout(() => setTerm(text.trim()), searchDelay);
    return () => clearTimeout(t);
  }, [text]);
  const server = useLoad(async () => unwrap(await core.GET('/server')));
  const info = server.data;
  // useLoad drops an answer once the term has changed, so a slow, older
  // search never replaces a newer one.
  const found = useLoad(async () => (term && info ? find(term, searchable(info)) : undefined), [term, !!info]);
  const settled = term && !found.loading;
  return (
    <Page title="Search">
      <form role="search" onSubmit={(e) => e.preventDefault()}>
        <Field label="Search your media">{(id) => <input id={id} type="search" maxLength={200} autoComplete="off" value={text} onChange={(e) => setText(e.target.value)} />}</Field>
      </form>
      <ErrorNote error={server.error} onRetry={server.reload} />
      <ErrorNote error={settled ? (found.error ?? found.data?.error) : undefined} onRetry={found.reload} />
      {term && found.loading && <Loading label="Searching" />}
      {settled && found.data?.groups.length === 0 && (
        <p className="muted" role="status">
          Nothing matches.
        </p>
      )}
      {settled &&
        found.data?.groups.map(([g, hits]) => (
          <Section key={g} title={groupNames[g]}>
            <ul className="hits">
              {hits.map((h) => (
                <li key={h.key} className="titled">
                  <Artwork src={h.art} size="thumb" />
                  <Link to={h.to}>
                    <Name>{h.title}</Name>
                  </Link>
                </li>
              ))}
            </ul>
          </Section>
        ))}
    </Page>
  );
}
