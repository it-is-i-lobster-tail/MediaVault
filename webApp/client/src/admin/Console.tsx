import { configureSession, getSession, type SessionState } from '../api/client';
import { Page } from '../components/ui';
import { Account, ClaimSetup } from '../screens/Account';
import { Audit } from '../screens/Audit';
import { Downloads } from '../screens/Downloads';
import { NotFound, Shell } from '../shell';
import { AudioLibraries } from './AudioLibraries';
import { Dashboard } from './Dashboard';
import { Edge } from './Edge';
import { Podcasts } from './Podcasts';
import { System } from './System';
import { UserDetail, Users } from './Users';
import { ScanReport, VideoLibraries } from './VideoLibraries';

configureSession('admin');

export const nav = [
  { to: '/admin', label: 'Overview' },
  { to: '/admin/users', label: 'Users' },
  { to: '/admin/video', label: 'Video libraries' },
  { to: '/admin/audio', label: 'Music and audiobooks' },
  { to: '/admin/podcasts', label: 'Podcasts' },
  { to: '/admin/downloads', label: 'Audio downloads' },
  { to: '/admin/edge', label: 'Edge' },
  { to: '/admin/system', label: 'System' },
  { to: '/admin/audit', label: 'Audit' },
  { to: '/admin/account', label: 'Your account' },
];

/** Someone signed in who is not an admin sees only the way to become one. */
function gate(s: SessionState) {
  if (s.user?.is_admin) return undefined;
  return (
    <Page title="Admins only">
      <p>This account is not an admin of this server. Ask an admin, or use the setup code if the server has no admin yet.</p>
      <ClaimSetup />
    </Page>
  );
}

function under(path: string, prefix: string): string | undefined {
  if (!path.startsWith(prefix)) return undefined;
  const rest = path.slice(prefix.length);
  return rest && !rest.includes('/') ? decodeURIComponent(rest) : undefined;
}

export function route(path: string) {
  const user = getSession().user;
  switch (path) {
    case '/admin':
    case '/admin/':
      return <Dashboard />;
    case '/admin/users':
      return <Users />;
    case '/admin/video':
      return <VideoLibraries />;
    case '/admin/audio':
      return <AudioLibraries />;
    case '/admin/podcasts':
      return <Podcasts />;
    case '/admin/downloads':
      return <Downloads />;
    case '/admin/edge':
      return <Edge />;
    case '/admin/system':
      return <System />;
    case '/admin/audit':
      return <Audit />;
    case '/admin/account':
      return user ? <Account user={user} /> : null;
  }
  let id = under(path, '/admin/users/');
  if (id) return <UserDetail id={id} />;
  id = under(path, '/admin/video/scans/');
  if (id) return <ScanReport id={id} />;
  return <NotFound home="/admin" />;
}

export function Console() {
  return (
    <Shell brand="MediaVault admin" nav={nav} gate={gate}>
      {route}
    </Shell>
  );
}
