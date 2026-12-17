import { core, currentSession, loadSession, unwrap } from './client';

/** How this browser appears in the account's device list. */
function device() {
  return { device_name: currentSession() === 'admin' ? 'Admin console (web)' : 'MediaVault (web)', device_platform: 'other' as const };
}

function b64url(bytes: ArrayBuffer | Uint8Array): string {
  const b = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
  let s = '';
  b.forEach((c) => (s += String.fromCharCode(c)));
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function fromB64url(s: string): Uint8Array<ArrayBuffer> {
  const bin = atob(s.replace(/-/g, '+').replace(/_/g, '/'));
  const out = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function random(n: number): string {
  return b64url(crypto.getRandomValues(new Uint8Array(n)));
}

/** Where the page lives: the admin console under /admin, the media pages at the root. */
export function basePath(): string {
  return currentSession() === 'admin' ? '/admin' : '';
}

/** The path the identity provider sends the browser back to. */
export function callbackPath(): string {
  return `${basePath()}/auth/callback`;
}

const pendingKey = () => `mv-oidc-${currentSession()}`;

interface Pending {
  state: string;
  verifier: string;
  returnTo: string;
}

/**
 * Starts sign-in at the identity provider and leaves the page. The PKCE
 * verifier has to survive the trip, so it waits in this tab's session
 * storage; it is not a credential and is removed on return.
 */
export async function startOidc(returnTo: string): Promise<void> {
  const verifier = random(32);
  const state = random(16);
  const challenge = b64url(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier)));
  const res = unwrap(await core.POST('/auth/oidc/start', { body: { redirect_uri: window.location.origin + callbackPath(), state, code_challenge: challenge, ...device() } }));
  const url = new URL(res.authorization_url);
  if (url.protocol !== 'https:' && url.hostname !== 'localhost' && url.hostname !== '127.0.0.1') throw new Error('The sign-in address is not https.');
  window.sessionStorage.setItem(pendingKey(), JSON.stringify({ state, verifier, returnTo } satisfies Pending));
  window.location.assign(url);
}

/**
 * Completes the return from the identity provider. Resolves to the path to
 * show next; throws with a message for the sign-in screen.
 */
export async function finishOidc(query: URLSearchParams): Promise<string> {
  const raw = window.sessionStorage.getItem(pendingKey());
  window.sessionStorage.removeItem(pendingKey());
  const pending = raw ? (JSON.parse(raw) as Pending) : undefined;
  if (!pending || query.get('state') !== pending.state) throw new Error('This sign-in was not started in this tab. Start again.');
  const code = query.get('code');
  if (!code) throw new Error(query.get('error') === 'access_denied' ? 'The identity provider refused the sign-in.' : 'The identity provider could not complete the sign-in.');
  unwrap(await core.POST('/auth/oidc/exchange', { body: { code, code_verifier: pending.verifier } }));
  await loadSession();
  return pending.returnTo.startsWith('/') && !pending.returnTo.startsWith('//') ? pending.returnTo : basePath() || '/';
}

export interface EmailRequest {
  email: string;
  requestId: string;
  codeLength: number;
}

export async function startEmail(email: string): Promise<EmailRequest> {
  const r = unwrap(await core.POST('/auth/email/start', { body: { email } }));
  return { email, requestId: r.request_id, codeLength: r.code_length };
}

export async function verifyEmail(req: EmailRequest, code: string): Promise<void> {
  unwrap(await core.POST('/auth/email/verify', { body: { request_id: req.requestId, email: req.email, code, ...device() } }));
  await loadSession();
}

export function passkeysSupported(): boolean {
  return typeof window.PublicKeyCredential === 'function';
}

export async function signInWithPasskey(): Promise<void> {
  const start = unwrap(await core.POST('/auth/passkey/start'));
  const o = start.options;
  const cred = (await navigator.credentials.get({
    publicKey: { challenge: fromB64url(o.challenge), rpId: o.rp_id, timeout: o.timeout_ms, userVerification: o.user_verification as UserVerificationRequirement },
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error('No passkey was chosen.');
  const a = cred.response as AuthenticatorAssertionResponse;
  unwrap(
    await core.POST('/auth/passkey/finish', {
      body: {
        ceremony_id: start.ceremony_id,
        credential: { id: cred.id, client_data_json: b64url(a.clientDataJSON), authenticator_data: b64url(a.authenticatorData), signature: b64url(a.signature), user_handle: a.userHandle ? b64url(a.userHandle) : '' },
        ...device(),
      },
    }),
  );
  await loadSession();
}

/** Adds a passkey for the signed-in account on this device. */
export async function registerPasskey(name: string): Promise<void> {
  const start = unwrap(await core.POST('/auth/passkeys/register/start'));
  const o = start.options;
  const cred = (await navigator.credentials.create({
    publicKey: {
      challenge: fromB64url(o.challenge),
      rp: { id: o.rp_id, name: o.rp_name },
      user: { id: fromB64url(o.user_id), name: o.user_name, displayName: o.user_display_name },
      pubKeyCredParams: o.algorithms.map((alg) => ({ type: 'public-key' as const, alg })),
      timeout: o.timeout_ms,
      excludeCredentials: o.exclude_credentials.map((c) => ({ type: 'public-key' as const, id: fromB64url(c.id), transports: c.transports as AuthenticatorTransport[] })),
      authenticatorSelection: { residentKey: o.resident_key as ResidentKeyRequirement, userVerification: o.user_verification as UserVerificationRequirement },
      attestation: o.attestation as AttestationConveyancePreference,
    },
  })) as PublicKeyCredential | null;
  if (!cred) throw new Error('No passkey was created.');
  const a = cred.response as AuthenticatorAttestationResponse;
  unwrap(
    await core.POST('/auth/passkeys/register/finish', {
      body: {
        ceremony_id: start.ceremony_id,
        name: name || undefined,
        credential: { id: cred.id, client_data_json: b64url(a.clientDataJSON), attestation_object: b64url(a.attestationObject), transports: a.getTransports?.() },
      },
    }),
  );
}
