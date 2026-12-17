import { useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react';
import { getSession, loadSession, setSession, signOut, subscribeSession, type SessionState } from './api/client';
import { basePath, callbackPath, finishOidc } from './api/signin';
import { Link, navigate, usePath } from './router';
import { SignIn } from './screens/SignIn';
import { Name } from './components/ui';

export interface NavItem {
  to: string;
  label: string;
}

/**
 * What both pages share: finding out who is signed in, the return from the
 * identity provider, the sign-in screen, and the frame around a screen.
 */
export function Shell({ brand, nav, gate, children }: { brand: string; nav: NavItem[]; gate?: (s: SessionState) => ReactNode; children: (path: string) => ReactNode }) {
  const session = useSyncExternalStore(subscribeSession, getSession);
  const path = usePath();
  const [callbackError, setCallbackError] = useState('');
  const returning = path === callbackPath();
  // The return from the identity provider can be redeemed only once, even
  // when the effect runs twice.
  const redeeming = useRef<Promise<string>>(undefined);
  useEffect(() => {
    if (!returning) {
      if (!redeeming.current) void loadSession();
      return;
    }
    redeeming.current ??= finishOidc(new URLSearchParams(window.location.search));
    redeeming.current.then(
      (to) => navigate(to, true),
      (e: unknown) => {
        setCallbackError(e instanceof Error ? e.message : 'Sign-in failed.');
        setSession({ status: 'signed-out', user: undefined });
        navigate(basePath() || '/', true);
      },
    );
  }, [returning]);

  if (session.status === 'unknown' || returning) {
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
          <strong>The page did not load.</strong> {session.error}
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
  if (session.status === 'signed-out') return <SignIn title={brand} reason={session.reason} returnTo={path} error={callbackError} />;
  const refused = gate?.(session);
  const home = basePath() || '/';
  const active = (to: string) => (to === home ? path === home : path === to || path.startsWith(to + '/'));
  return (
    <div className="shell">
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header className="topbar">
        <span className="brand">{brand}</span>
        <span className="muted small">{session.user && <Name>{session.user.display_name}</Name>}</span>
        <button type="button" className="secondary" onClick={() => void signOut()}>
          Sign out
        </button>
      </header>
      <nav className="sidenav" aria-label="Sections">
        <ul>
          {(refused ? [] : nav).map((n) => (
            <li key={n.to}>
              <Link to={n.to} aria-current={active(n.to) ? 'page' : undefined}>
                {n.label}
              </Link>
            </li>
          ))}
        </ul>
      </nav>
      <main id="main" className="content" tabIndex={-1}>
        {refused ?? children(path)}
      </main>
    </div>
  );
}

export function NotFound({ home }: { home: string }) {
  return (
    <>
      <h1 tabIndex={-1}>Not found</h1>
      <p>
        <Link to={home}>Back to the start</Link>
      </p>
    </>
  );
}
