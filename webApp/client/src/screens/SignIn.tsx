import { useEffect, useState, type FormEvent } from 'react';
import { core, unwrap, type Core } from '../api/client';
import { passkeysSupported, signInWithPasskey, startEmail, startOidc, verifyEmail, type EmailRequest } from '../api/signin';
import { describe } from '../components/ui';
import { ApiError } from '../api/client';

const notes: Record<string, string> = {
  expired: 'Your session ended. Sign in again.',
  'signed-out': 'You signed out of this browser.',
};

function message(e: unknown): string {
  if (e instanceof ApiError) {
    if (e.code === 'invalid_email_code') return 'That code was not accepted. Check it, or ask for a new one.';
    if (e.code === 'passkey_failed') return 'That passkey was not accepted.';
    if (e.code === 'redirect_not_allowed') return 'This address is not on the server’s sign-in allowlist (MEDIAVAULT_OIDC_REDIRECTS).';
    if (e.status === 429) return 'Too many attempts. Wait a moment and try again.';
    return describe(e.code);
  }
  if (e instanceof DOMException && e.name === 'NotAllowedError') return 'The passkey prompt was dismissed.';
  return e instanceof Error && e.message ? e.message : 'Sign-in failed. Check that the server can be reached.';
}

/**
 * Sign-in for both pages: the identity provider, an emailed code or a
 * passkey, whichever the server offers.
 */
export function SignIn({ title, reason, returnTo, error: initialError }: { title: string; reason: '' | 'expired' | 'signed-out'; returnTo: string; error?: string }) {
  const [methods, setMethods] = useState<Core['SignInMethods']>();
  const [error, setError] = useState(initialError ?? '');
  const [busy, setBusy] = useState(false);
  const [email, setEmail] = useState('');
  const [code, setCode] = useState('');
  const [pending, setPending] = useState<EmailRequest>();

  useEffect(() => {
    let live = true;
    core
      .GET('/server')
      .then((r) => live && setMethods(unwrap(r).sign_in))
      .catch(() => live && setError('The server could not be reached.'));
    return () => {
      live = false;
    };
  }, []);

  const attempt = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError('');
    try {
      await fn();
    } catch (e) {
      setError(message(e));
    } finally {
      setBusy(false);
    }
  };
  const sendCode = (e: FormEvent) => {
    e.preventDefault();
    void attempt(async () => setPending(await startEmail(email.trim())));
  };
  const checkCode = (e: FormEvent) => {
    e.preventDefault();
    if (pending) void attempt(() => verifyEmail(pending, code.trim()));
  };
  const none = methods && !methods.oidc && !methods.email && !(methods.passkey && passkeysSupported());

  return (
    <main className="center">
      <div className="card signin">
        <h1>{title}</h1>
        {reason && (
          <p className="notice notice-info" role="status">
            {notes[reason]}
          </p>
        )}
        {error && (
          <p className="notice notice-bad" role="alert">
            {error}
          </p>
        )}
        {!methods && !error && (
          <p className="muted" role="status">
            Loading…
          </p>
        )}
        {none && <p className="muted">This server has no sign-in method a browser can use. Configure an identity provider or an email relay.</p>}
        {methods?.oidc && (
          <button type="button" disabled={busy} onClick={() => void attempt(() => startOidc(returnTo))}>
            Sign in with your identity provider
          </button>
        )}
        {methods?.passkey && passkeysSupported() && (
          <button type="button" className="secondary" disabled={busy} onClick={() => void attempt(signInWithPasskey)}>
            Sign in with a passkey
          </button>
        )}
        {methods?.email && !pending && (
          <form onSubmit={sendCode}>
            <div className="field">
              <label htmlFor="email">Email address</label>
              <input id="email" name="email" type="email" autoComplete="email" required maxLength={254} value={email} onChange={(e) => setEmail(e.target.value)} />
            </div>
            <button type="submit" className="secondary" disabled={busy || email.trim() === ''}>
              Email me a sign-in code
            </button>
          </form>
        )}
        {pending && (
          <form onSubmit={checkCode}>
            <p className="muted" id="code-help">
              If {pending.email} can sign in here, a {pending.codeLength}-digit code is on its way.
            </p>
            <div className="field">
              <label htmlFor="code">Sign-in code</label>
              <input id="code" name="code" inputMode="numeric" autoComplete="one-time-code" required pattern="[0-9]*" maxLength={pending.codeLength} aria-describedby="code-help" value={code} onChange={(e) => setCode(e.target.value)} />
            </div>
            <button type="submit" disabled={busy || code.trim().length !== pending.codeLength}>
              Sign in
            </button>{' '}
            <button
              type="button"
              className="secondary"
              disabled={busy}
              onClick={() => {
                setPending(undefined);
                setCode('');
              }}
            >
              Use another address
            </button>
          </form>
        )}
      </div>
    </main>
  );
}
