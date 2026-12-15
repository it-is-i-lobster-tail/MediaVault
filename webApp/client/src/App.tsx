import { useEffect, useSyncExternalStore } from 'react';
import { getSession, loadSession, setSession, signOut, subscribeSession, type CredentialStatus } from './api/client';
import { Link, usePath } from './router';
import { SignIn } from './screens/SignIn';
import { Dashboard } from './screens/Dashboard';
import { Libraries } from './screens/Libraries';
import { Accounts, AccountDetail } from './screens/Accounts';
import { Devices } from './screens/Devices';
import { Permissions } from './screens/Permissions';
import { Podcasts } from './screens/Podcasts';
import { Downloads } from './screens/Downloads';
import { Audit } from './screens/Audit';
import { Security } from './screens/Security';
import { System } from './screens/System';

export const nav = [
  { to: '/', label: 'Dashboard' },
  { to: '/libraries', label: 'Libraries' },
  { to: '/accounts', label: 'Accounts' },
  { to: '/devices', label: 'Devices' },
  { to: '/permissions', label: 'Permissions' },
  { to: '/podcasts', label: 'Podcasts' },
  { to: '/downloads', label: 'Downloads & transcoding' },
  { to: '/security', label: 'Security' },
  { to: '/system', label: 'System' },
  { to: '/audit', label: 'Audit' },
];

const credentialNames: Record<string, string> = { browser_certificate: 'browser certificate', api_certificate: 'API client certificate' };

/** Warns when one of the console's own certificates is due or expired. */
function CredentialWarning({ credentials }: { credentials?: Record<string, CredentialStatus | null> }) {
  const due = Object.entries(credentials ?? {}).filter((e): e is [string, CredentialStatus] => !!e[1]?.renewal_due);
  if (due.length === 0) return null;
  return (
    <div className="notice notice-warn" role="status">
      {due.map(([k, v]) => (
        <p key={k}>
          The console’s {credentialNames[k] ?? k} {v.expired ? 'has expired' : 'expires soon'} ({v.not_after.replace('T', ' ').replace('Z', ' UTC')}). Renew it with <code>make console-renew</code>.
        </p>
      ))}
    </div>
  );
}

function Screen({ path }: { path: string }) {
  if (path.startsWith('/accounts/')) return <AccountDetail id={decodeURIComponent(path.slice('/accounts/'.length))} />;
  switch (path) {
    case '/':
      return <Dashboard />;
    case '/libraries':
      return <Libraries />;
    case '/accounts':
      return <Accounts />;
    case '/devices':
      return <Devices />;
    case '/permissions':
      return <Permissions />;
    case '/podcasts':
      return <Podcasts />;
    case '/downloads':
      return <Downloads />;
    case '/security':
      return <Security />;
    case '/system':
      return <System />;
    case '/audit':
      return <Audit />;
    default:
      return (
        <>
          <h1 tabIndex={-1}>Not found</h1>
          <p>
            <Link to="/">Back to the dashboard</Link>
          </p>
        </>
      );
  }
}

export function App() {
  const session = useSyncExternalStore(subscribeSession, getSession);
  const path = usePath();
  useEffect(() => {
    void loadSession();
  }, []);
  if (session.status === 'unknown') {
    return (
      <main className="center" aria-busy="true">
        <p role="status">Loading…</p>
      </main>
    );
  }
  if (session.status === 'error') {
    return (
      <main className="center">
        <div className="notice notice-bad" role="alert">
          <strong>The console did not load.</strong> {session.error}
        </div>
        <button
          type="button"
          onClick={() => {
            setSession({ status: 'unknown' });
            void loadSession();
          }}
        >
          Try again
        </button>
      </main>
    );
  }
  if (session.status === 'signed-out') return <SignIn named={session.named} reason={session.reason} />;
  const active = (to: string) => (to === '/' ? path === '/' : path === to || path.startsWith(to + '/'));
  return (
    <div className="shell">
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header className="topbar">
        <span className="brand">Neptone console</span>
        <span className="muted small" title="Session tag (also sent to the API logs)">
          {session.operator ? session.operator + ' · ' : ''}session {session.tag}
        </span>
        <button type="button" className="secondary" onClick={() => void signOut()}>
          Sign out
        </button>
      </header>
      <nav className="sidenav" aria-label="Sections">
        <ul>
          {nav.map((n) => (
            <li key={n.to}>
              <Link to={n.to} aria-current={active(n.to) ? 'page' : undefined}>
                {n.label}
              </Link>
            </li>
          ))}
        </ul>
      </nav>
      <main id="main" className="content" tabIndex={-1}>
        <CredentialWarning credentials={session.credentials} />
        <Screen path={path} />
      </main>
    </div>
  );
}
