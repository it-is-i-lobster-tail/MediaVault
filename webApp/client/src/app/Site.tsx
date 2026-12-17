import { configureSession, getSession } from '../api/client';
import { Page, Section } from '../components/ui';
import { Link } from '../router';
import { Account } from '../screens/Account';
import { NotFound, Shell } from '../shell';
import { Audiobooks, Music, PodcastShows, Videos } from './Media';

configureSession('app');

export const nav = [
  { to: '/', label: 'Home' },
  { to: '/video', label: 'Video' },
  { to: '/music', label: 'Music' },
  { to: '/audiobooks', label: 'Audiobooks' },
  { to: '/podcasts', label: 'Podcasts' },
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
  if (path === '/music') return <Music />;
  if (path === '/audiobooks') return <Audiobooks />;
  if (path === '/podcasts') return <PodcastShows />;
  if (path === '/video') return <Videos />;
  let id = under(path, '/music/albums/');
  if (id) return <Music albumId={id} />;
  id = under(path, '/audiobooks/');
  if (id) return <Audiobooks bookId={id} />;
  id = under(path, '/podcasts/');
  if (id) return <PodcastShows showId={id} />;
  id = under(path, '/video/libraries/');
  if (id) return <Videos libraryId={id} />;
  id = under(path, '/video/items/');
  if (id) return <Videos itemId={id} />;
  return <NotFound home="/" />;
}

export function Site() {
  return (
    <Shell brand="MediaVault" nav={nav}>
      {route}
    </Shell>
  );
}
