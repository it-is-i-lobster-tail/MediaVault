import { useState, type FormEvent } from 'react';
import { api, core, unwrap, video, type Video } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, Loading, Name, Page, Section, Table } from '../components/ui';
import { dateTimeMs, relativeMs } from '../format';
import { useAction, useLoad } from '../hooks';
import { Link, navigate } from '../router';

type User = Video['AdminUser'];

/** Every page of a cursor-paged list. */
async function all<T>(page: (cursor?: string) => Promise<{ items: T[]; next_cursor?: string | null }>): Promise<T[]> {
  const out: T[] = [];
  let cursor: string | undefined;
  do {
    const p = await page(cursor);
    out.push(...p.items);
    cursor = p.next_cursor ?? undefined;
  } while (cursor);
  return out;
}

export const loadUsers = () => all<User>(async (cursor) => unwrap(await video.GET('/admin/users', { params: { query: { cursor, limit: 200 } } })));
export const loadVideoLibraries = () => all<Video['AdminLibrary']>(async (cursor) => unwrap(await video.GET('/admin/libraries', { params: { query: { cursor, limit: 200 } } })));

function Flags({ u }: { u: User }) {
  return (
    <>
      {u.is_admin && <Badge tone="info">admin</Badge>} {u.disabled && <Badge tone="bad">disabled</Badge>} {u.identities.length > 0 && <Badge>identity provider</Badge>}
    </>
  );
}

function CreateUser({ onDone }: { onDone: (u: User) => void }) {
  const [name, setName] = useState('');
  const [email, setEmail] = useState('');
  const [subject, setSubject] = useState('');
  const [admin, setAdmin] = useState(false);
  const create = useAction(async () =>
    unwrap(await video.POST('/admin/users', { body: { display_name: name.trim(), email: email.trim() || undefined, oidc_subject: subject.trim() || undefined, is_admin: admin, all_libraries: false, may_download: true } })),
  );
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const u = await create.run();
    if (u) onDone(u);
  };
  return (
    <Section title="Add a user">
      <form onSubmit={submit}>
        <Field label="Display name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        <Field label="Sign-in email" hint="For emailed sign-in codes. Leave empty for a user who signs in through the identity provider.">
          {(id, d) => <input id={id} type="email" aria-describedby={d} maxLength={254} value={email} onChange={(e) => setEmail(e.target.value)} />}
        </Field>
        <Field label="Identity provider subject" hint="Optional: links the user to that identity before their first sign-in.">
          {(id, d) => <input id={id} aria-describedby={d} value={subject} onChange={(e) => setSubject(e.target.value)} />}
        </Field>
        <label className="check">
          <input type="checkbox" checked={admin} onChange={(e) => setAdmin(e.target.checked)} /> Admin
        </label>
        <ErrorNote error={create.error} />
        <button type="submit" disabled={create.busy || name.trim() === ''}>
          Add user
        </button>
      </form>
    </Section>
  );
}

export function Users() {
  const users = useLoad(loadUsers);
  return (
    <Page title="Users">
      <ErrorNote error={users.error} onRetry={users.reload} />
      {users.loading && !users.data && <Loading />}
      {users.data && (
        <Section title="Everyone who can sign in">
          <Table caption="Users" head={['Name', 'Email', 'Video libraries', 'Created', '']}>
            {users.data.map((u) => (
              <tr key={u.id}>
                <td>
                  <Link to={`/admin/users/${encodeURIComponent(u.id)}`}>
                    <Name>{u.display_name}</Name>
                  </Link>{' '}
                  <Flags u={u} />
                </td>
                <td>{u.email ?? '—'}</td>
                <td>{u.all_libraries ? 'all' : u.library_ids.length}</td>
                <td title={dateTimeMs(u.created_at)}>{relativeMs(u.created_at)}</td>
                <td />
              </tr>
            ))}
          </Table>
        </Section>
      )}
      <CreateUser onDone={(u) => navigate(`/admin/users/${encodeURIComponent(u.id)}`)} />
    </Page>
  );
}

function Details({ u, self, onChange }: { u: User; self: boolean; onChange: () => void }) {
  const [name, setName] = useState(u.display_name);
  const [email, setEmail] = useState(u.email ?? '');
  const patch = useAction(async (body: Video['UpdateUserRequest']) => {
    unwrap(await video.PATCH('/admin/users/{user_id}', { params: { path: { user_id: u.id } }, body }));
    onChange();
  });
  const linked = u.identities.length > 0;
  return (
    <Section title="Details">
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void patch.run({ display_name: name.trim(), ...(linked ? {} : { email: email.trim() }) });
        }}
      >
        <Field label="Display name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        {!linked && (
          <Field label="Sign-in email" hint="Empty removes it.">
            {(id, d) => <input id={id} type="email" aria-describedby={d} maxLength={254} value={email} onChange={(e) => setEmail(e.target.value)} />}
          </Field>
        )}
        {linked && <p className="muted">Signs in through the identity provider ({u.identities.map((i) => i.issuer).join(', ')}).</p>}
        <button type="submit" disabled={patch.busy}>
          Save
        </button>
      </form>
      <div className="row">
        <label className="check">
          <input type="checkbox" checked={u.is_admin} disabled={patch.busy || self} onChange={(e) => void patch.run({ is_admin: e.target.checked })} /> Admin
        </label>
        <label className="check">
          <input type="checkbox" checked={u.may_download} disabled={patch.busy} onChange={(e) => void patch.run({ may_download: e.target.checked })} /> May download video
        </label>
        <label className="check">
          <input type="checkbox" checked={u.disabled} disabled={patch.busy || self} onChange={(e) => void patch.run({ disabled: e.target.checked })} /> Disabled (ends every session, refuses every sign-in)
        </label>
      </div>
      {self && <p className="muted small">This is you: you cannot remove your own admin right or disable yourself here.</p>}
      <ErrorNote error={patch.error} />
    </Section>
  );
}

function VideoAccess({ u, onChange }: { u: User; onChange: () => void }) {
  const libs = useLoad(loadVideoLibraries);
  const [allLibs, setAllLibs] = useState(u.all_libraries);
  const [ids, setIds] = useState(() => new Set(u.library_ids));
  const save = useAction(async () => {
    unwrap(await video.PUT('/admin/users/{user_id}/libraries', { params: { path: { user_id: u.id } }, body: { all_libraries: allLibs, library_ids: [...ids] } }));
    onChange();
  });
  return (
    <Section title="Video libraries">
      <ErrorNote error={libs.error} onRetry={libs.reload} />
      <label className="check">
        <input type="checkbox" checked={allLibs} onChange={(e) => setAllLibs(e.target.checked)} /> All libraries, including ones added later
      </label>
      {!allLibs &&
        libs.data?.map((l) => (
          <label className="check" key={l.id}>
            <input
              type="checkbox"
              checked={ids.has(l.id)}
              onChange={(e) => {
                const next = new Set(ids);
                if (e.target.checked) next.add(l.id);
                else next.delete(l.id);
                setIds(next);
              }}
            />{' '}
            <Name>{l.name}</Name> <span className="muted small">({l.kind})</span>
          </label>
        ))}
      {!allLibs && libs.data?.length === 0 && <p className="muted">No video libraries yet.</p>}
      <ErrorNote error={save.error} />
      <button type="button" disabled={save.busy} onClick={() => void save.run()}>
        Save video access
      </button>
    </Section>
  );
}

/** Music, audiobook and podcast grants are a separate list, replaced as a whole. */
function AudioAccess({ u }: { u: User }) {
  const libs = useLoad(async () => [...new Set(unwrap(await api.GET('/admin/scans')).scans.map((s) => s.library_id))].sort());
  const [ids, setIds] = useState(() => new Set<string>());
  const [saved, setSaved] = useState(false);
  const save = useAction(async () => {
    unwrap(await api.PUT('/admin/accounts/{id}/grants', { params: { path: { id: u.id } }, body: { libraries: [...ids] } }));
    setSaved(true);
  });
  if (libs.notAvailable) return null;
  return (
    <Section title="Music, audiobook and podcast libraries">
      <ErrorNote error={libs.error} onRetry={libs.reload} />
      <p className="muted">Saving replaces whatever this user was granted before. The server does not list current grants, so tick everything they should have.</p>
      {libs.data?.map((id) => (
        <label className="check" key={id}>
          <input
            type="checkbox"
            checked={ids.has(id)}
            onChange={(e) => {
              const next = new Set(ids);
              if (e.target.checked) next.add(id);
              else next.delete(id);
              setIds(next);
              setSaved(false);
            }}
          />{' '}
          <Name>{id}</Name>
        </label>
      ))}
      <ErrorNote error={save.error} />
      <button type="button" disabled={save.busy} onClick={() => void save.run()}>
        Replace grants
      </button>{' '}
      {saved && (
        <span role="status" className="muted">
          Saved.
        </span>
      )}
    </Section>
  );
}

function Devices({ u }: { u: User }) {
  const devices = useLoad(() => all<Video['Device']>(async (cursor) => unwrap(await video.GET('/admin/users/{user_id}/devices', { params: { path: { user_id: u.id }, query: { cursor, limit: 200 } } }))), [u.id]);
  const [removing, setRemoving] = useState<Video['Device']>();
  const remove = useAction(async (d: Video['Device']) => {
    unwrap(await video.DELETE('/admin/devices/{device_id}', { params: { path: { device_id: d.id } } }));
    setRemoving(undefined);
    devices.reload();
  });
  return (
    <Section title="Devices">
      <ErrorNote error={devices.error ?? remove.error} onRetry={devices.reload} />
      <Table caption="Devices" head={['Device', 'Signed in by', 'Last seen', 'Last address', '']} empty="No devices.">
        {devices.data?.map((d) => (
          <tr key={d.id}>
            <td>
              <Name>{d.name}</Name> <span className="muted small">{d.platform}</span> {d.current && <Badge tone="info">this browser</Badge>} {!d.signed_in && <Badge>signed out</Badge>}
            </td>
            <td>{d.sign_in_method ?? '—'}</td>
            <td title={dateTimeMs(d.last_seen_at)}>{relativeMs(d.last_seen_at)}</td>
            <td>{d.last_ip ?? '—'}</td>
            <td>
              {!d.current && (
                <button type="button" className="secondary" onClick={() => setRemoving(d)}>
                  Remove
                </button>
              )}
            </td>
          </tr>
        ))}
      </Table>
      {removing && (
        <Confirm title={`Remove ${removing.name}?`} confirmLabel="Remove device" busy={remove.busy} onConfirm={() => void remove.run(removing)} onCancel={() => setRemoving(undefined)}>
          <p>The device is signed out at once and has to sign in again.</p>
        </Confirm>
      )}
    </Section>
  );
}

export function UserDetail({ id }: { id: string }) {
  const user = useLoad(async () => unwrap(await video.GET('/admin/users/{user_id}', { params: { path: { user_id: id } } })), [id]);
  const me = useLoad(async () => unwrap(await core.GET('/me')));
  const [deleting, setDeleting] = useState(false);
  const del = useAction(async () => {
    unwrap(await video.DELETE('/admin/users/{user_id}', { params: { path: { user_id: id } } }));
    navigate('/admin/users');
  });
  const u = user.data;
  const self = me.data?.id === id;
  return (
    <Page title={u ? <Name>{u.display_name}</Name> : 'User'}>
      <p>
        <Link to="/admin/users">All users</Link>
      </p>
      <ErrorNote error={user.error} onRetry={user.reload} />
      {user.loading && !u && <Loading />}
      {u && (
        <>
          <p>
            <Flags u={u} />
          </p>
          <Details key={u.updated_at} u={u} self={self} onChange={user.reload} />
          <VideoAccess key={`v${u.updated_at}`} u={u} onChange={user.reload} />
          <AudioAccess u={u} />
          <Devices u={u} />
          {!self && (
            <Section title="Delete">
              <p>Deletes the user with their devices, sessions, progress and favourites. This cannot be undone.</p>
              <ErrorNote error={del.error} />
              <button type="button" className="danger" onClick={() => setDeleting(true)}>
                Delete user
              </button>
              {deleting && (
                <Confirm title={`Delete ${u.display_name}?`} confirmLabel="Delete user" phrase={u.display_name} busy={del.busy} onConfirm={() => void del.run()} onCancel={() => setDeleting(false)}>
                  <p>Everything this user has on the server is removed.</p>
                </Confirm>
              )}
            </Section>
          )}
        </>
      )}
    </Page>
  );
}
