import type { ReactNode } from 'react';
import { configureSession, getSession } from '../api/client';
import { Page, Section } from '../components/ui';
import { Link } from '../router';
import { Account } from '../screens/Account';
import { NotFound, Shell } from '../shell';
import { Albums, Artist, Books, Shows, VideoLibraries, VideoLibrary } from './Browse';
import { Album, Book, Show, VideoItem } from './Media';
import { Search } from './Search';
import { SharedWithMe } from './Sharing';

configureSession('app');

export const nav = [
  { to: '/', label: 'Home' },
  { to: '/video', label: 'Video' },
  { to: '/music', label: 'Music' },
  { to: '/audiobooks', label: 'Audiobooks' },
  { to: '/podcasts', label: 'Podcasts' },
  { to: '/shared', label: 'Shared with me' },
  { to: '/search', label: 'Search' },
  { to: '/account', label: 'Your account' },
];

function Home() {
  return (
    <Page title="MediaVault">
      <Section title="What would you like?">
        <ul>
          {nav.slice(1, 5).map((n) => (
            <li key={n.to}>
              <Link to={n.to}>{n.label}</Link>
            </li>
          ))}
        </ul>
        <p className="muted small">These pages are a simple way in from a browser. The CueMark and Neptone apps do far more.</p>
      </Section>
    </Page>
  );
}

/** The id after a prefix, or undefined when the path is something else. */
function under(path: string, prefix: string): string | undefined {
  if (!path.startsWith(prefix)) return undefined;
  const rest = path.slice(prefix.length);
  return rest && !rest.includes('/') ? decodeURIComponent(rest) : undefined;
}

export function route(path: string) {
  const user = getSession().user;
  if (path === '/') return <Home />;
  if (path === '/account' && user) return <Account user={user} />;
  if (path === '/music') return <Albums />;
  if (path === '/audiobooks') return <Books />;
  if (path === '/podcasts') return <Shows />;
  if (path === '/video') return <VideoLibraries />;
  if (path === '/search') return <Search />;
  if (path === '/shared') return <SharedWithMe />;
  const pages: [string, (id: string) => ReactNode][] = [
    ['/music/libraries/', (id) => <Albums library={id} />],
    ['/music/albums/', (id) => <Album id={id} />],
    ['/music/artists/', (id) => <Artist id={id} />],
    ['/audiobooks/libraries/', (id) => <Books library={id} />],
    ['/audiobooks/', (id) => <Book id={id} />],
    ['/podcasts/', (id) => <Show id={id} />],
    ['/video/libraries/', (id) => <VideoLibrary id={id} />],
    ['/video/items/', (id) => <VideoItem id={id} />],
  ];
  for (const [prefix, page] of pages) {
    const id = under(path, prefix);
    if (id) return page(id);
  }
  return <NotFound home="/" />;
}

export function Site() {
  return (
    <Shell brand="MediaVault" nav={nav}>
      {route}
    </Shell>
  );
}
