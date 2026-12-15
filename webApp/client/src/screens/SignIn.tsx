import { useState, type FormEvent } from 'react';
import { signIn, startLogin } from '../api/client';

const notes: Record<string, string> = {
  expired: 'Your session ended. Sign in again.',
  'signed-out': 'You signed out. All console sessions have ended.',
};

export function SignIn({ reason, named }: { named?: boolean; reason: '' | 'expired' | 'signed-out' }) {
  const [secret, setSecret] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError('');
    if (named) {
      try {
        await startLogin();
      } catch {
        setError('Could not start operator sign-in. Please retry.');
        setBusy(false);
      }
      return;
    }
    const r = await signIn(secret).catch(() => ({ ok: false as const, code: 'network', retryAfter: 0 }));
    setBusy(false);
    if (r.ok) return;
    setSecret('');
    if (r.code === 'signin_locked') setError(`Too many attempts. Try again in ${r.retryAfter} s.`);
    else if (r.code === 'signin_failed') setError(r.retryAfter ? `That secret is not right. Further attempts are blocked for ${r.retryAfter} s.` : 'That secret is not right.');
    else setError('Sign-in failed. Check that the console can be reached.');
  };
  return (
    <main className="center">
      <form className="card signin" onSubmit={submit} aria-describedby="signin-help">
        <h1>Neptone console</h1>
        {reason && (
          <p className="notice notice-info" role="status">
            {named && reason === 'signed-out' ? 'You signed out of this browser.' : notes[reason]}
          </p>
        )}
        <p id="signin-help" className="muted">
          {named ? 'Use your operator account and passkey or security key.' : 'Sign in with the bootstrap secret provisioned for this console.'}
        </p>
        {!named && <div className="field">
          <label htmlFor="secret">Bootstrap secret</label>
          <input id="secret" name="secret" type="password" autoComplete="current-password" required minLength={32} value={secret} onChange={(e) => setSecret(e.target.value)} aria-invalid={error ? true : undefined} />
        </div>}
        {error && (
          <p className="notice notice-bad" role="alert">
            {error}
          </p>
        )}
        <button type="submit" disabled={busy || (!named && secret.length === 0)}>
          {busy ? 'Signing in…' : named ? 'Sign in with your provider' : 'Sign in'}
        </button>
      </form>
    </main>
  );
}
