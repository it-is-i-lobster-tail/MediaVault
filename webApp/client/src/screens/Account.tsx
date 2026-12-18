import { useState, type FormEvent } from 'react';
import { core, loadSession, unwrap, type Core } from '../api/client';
import { passkeysSupported, registerPasskey } from '../api/signin';
import { Badge, Confirm, ErrorNote, Field, Name, Page, ResourceTable, Section } from '../components/ui';
import { dateTimeMs, relativeMs } from '../format';
import { useAction, usePaged } from '../hooks';

function Passkeys() {
  const keys = usePaged(
    async (cursor) => unwrap(await core.GET('/auth/passkeys', { params: { query: { cursor } } })),
    (p) => p.items,
  );
  const [name, setName] = useState('');
  const [removing, setRemoving] = useState<Core['Passkey']>();
  const add = useAction(async () => {
    await registerPasskey(name.trim());
    setName('');
    keys.reload();
  });
  const remove = useAction(async (k: Core['Passkey']) => {
    unwrap(await core.DELETE('/auth/passkeys/{passkey_id}', { params: { path: { passkey_id: k.id } } }));
    setRemoving(undefined);
    keys.reload();
  });
  if (keys.error && 'code' in keys.error && keys.error.code === 'passkeys_disabled') {
    return (
      <Section title="Passkeys">
        <p className="muted">Passkeys need a public https address on this server.</p>
      </Section>
    );
  }
  return (
    <Section title="Passkeys">
      <ErrorNote error={add.error ?? remove.error} />
      <ResourceTable list={keys} caption="Passkeys" head={['Name', 'Added', 'Last used', '']} empty="No passkeys yet.">
        {(k) => (
          <tr key={k.id}>
            <td>
              <Name>{k.name}</Name> {k.backup_state && <Badge>synced</Badge>}
            </td>
            <td title={dateTimeMs(k.created_at)}>{relativeMs(k.created_at)}</td>
            <td>{k.last_used_at ? relativeMs(k.last_used_at) : 'never'}</td>
            <td>
              <button type="button" className="secondary" onClick={() => setRemoving(k)}>
                Remove
              </button>
            </td>
          </tr>
        )}
      </ResourceTable>
      {passkeysSupported() ? (
        <form
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            void add.run();
          }}
        >
          <Field label="Name for a new passkey" hint="For example the device it lives on.">
            {(id, d) => <input id={id} aria-describedby={d} maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}
          </Field>
          <button type="submit" disabled={add.busy}>
            Add a passkey on this device
          </button>
        </form>
      ) : (
        <p className="muted">This browser cannot create passkeys.</p>
      )}
      {removing && (
        <Confirm title={`Remove ${removing.name}?`} confirmLabel="Remove passkey" busy={remove.busy} onConfirm={() => void remove.run(removing)} onCancel={() => setRemoving(undefined)}>
          <p>It can no longer sign in. Sessions it started stay signed in.</p>
        </Confirm>
      )}
    </Section>
  );
}

function MyDevices() {
  const devices = usePaged(
    async (cursor) => unwrap(await core.GET('/me/devices', { params: { query: { cursor, limit: 200 } } })),
    (p) => p.items,
  );
  const remove = useAction(async (id: string) => {
    unwrap(await core.DELETE('/me/devices/{device_id}', { params: { path: { device_id: id } } }));
    devices.reload();
  });
  return (
    <Section title="Your devices">
      <ErrorNote error={remove.error} />
      <ResourceTable list={devices} caption="Your devices" head={['Device', 'Signed in by', 'Last seen', '']} empty="No devices.">
        {(d) => (
          <tr key={d.id}>
            <td>
              <Name>{d.name}</Name> <span className="muted small">{d.platform}</span> {d.current && <Badge tone="info">this browser</Badge>}
            </td>
            <td>{d.sign_in_method ?? '—'}</td>
            <td title={dateTimeMs(d.last_seen_at)}>{relativeMs(d.last_seen_at)}</td>
            <td>
              {!d.current && (
                <button type="button" className="secondary" disabled={remove.busy} onClick={() => void remove.run(d.id)}>
                  Sign out and remove
                </button>
              )}
            </td>
          </tr>
        )}
      </ResourceTable>
    </Section>
  );
}

/** Approving the code a TV shows signs that TV in as you. */
function Pairing({ admin }: { admin: boolean }) {
  const [code, setCode] = useState('');
  const [request, setRequest] = useState<Core['PairRequest']>();
  const [done, setDone] = useState('');
  const body = () => ({ body: { user_code: code.trim().toUpperCase() } });
  const lookup = useAction(async () => {
    setDone('');
    setRequest(unwrap(await core.POST('/auth/pair/lookup', body())));
  });
  const decide = useAction(async (approve: boolean) => {
    unwrap(await core.POST(approve ? '/auth/pair/approve' : '/auth/pair/deny', body()));
    setRequest(undefined);
    setCode('');
    setDone(approve ? 'Approved. The device is signing in.' : 'Denied.');
  });
  return (
    <Section title="Pair a TV or another device">
      <form
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          void lookup.run();
        }}
      >
        <Field label="Code shown on the device">{(id) => <input id={id} required autoComplete="off" spellCheck={false} maxLength={12} value={code} onChange={(e) => setCode(e.target.value)} />}</Field>
        <button type="submit" className="secondary" disabled={lookup.busy || code.trim() === ''}>
          Look up
        </button>
      </form>
      <ErrorNote error={lookup.error ?? decide.error} />
      {request && (
        <div className="notice notice-info">
          <p>
            <Name>{request.device_name}</Name> ({request.device_platform}) asked from {request.requested_ip}, {relativeMs(request.requested_at)}.
          </p>
          {admin && <p>You are an admin: the device will be signed in with your admin rights.</p>}
          <button type="button" disabled={decide.busy} onClick={() => void decide.run(true)}>
            Approve
          </button>{' '}
          <button type="button" className="secondary" disabled={decide.busy} onClick={() => void decide.run(false)}>
            Deny
          </button>
        </div>
      )}
      {done && <p role="status">{done}</p>}
    </Section>
  );
}

/** While the server has no admin, the code in its log makes a signed-in user one. */
export function ClaimSetup() {
  const [code, setCode] = useState('');
  const claim = useAction(async () => {
    unwrap(await core.POST('/setup/claim', { body: { code: code.trim() } }));
    await loadSession();
  });
  return (
    <Section title="Become this server's first admin">
      <p>The server logs a one-time setup code at start-up while it has no admin.</p>
      <form
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          void claim.run();
        }}
      >
        <Field label="Setup code">{(id) => <input id={id} required autoComplete="off" spellCheck={false} value={code} onChange={(e) => setCode(e.target.value)} />}</Field>
        <ErrorNote error={claim.error} />
        <button type="submit" disabled={claim.busy || code.trim() === ''}>
          Claim
        </button>
      </form>
    </Section>
  );
}

export function Account({ user }: { user: Core['User'] }) {
  return (
    <Page title="Your account">
      <Section title="You">
        <p>
          <Name>{user.display_name}</Name> {user.is_admin && <Badge tone="info">admin</Badge>}
        </p>
        <p className="muted">{user.email ?? 'No sign-in email.'}</p>
      </Section>
      <Passkeys />
      <MyDevices />
      <Pairing admin={user.is_admin} />
    </Page>
  );
}
