import { useId, useState, type FormEvent } from 'react';
import { ApiError, core, getSession, unwrap, video, type Core, type Video } from '../api/client';
import { Badge, Confirm, describe, ErrorNote, Field, LoadMore, Loading, Name, Page, plain, ResourceTable, Section } from '../components/ui';
import { dateTimeMs, relativeMs } from '../format';
import { useAction, useLoad, useNow, usePaged } from '../hooks';
import { Link } from '../router';
import { AudioScans, scanReportPath, VideoScans } from './Scans';

type Library = Core['Library'];
type Kind = Core['LibraryKind'];
type UserRef = Core['UserRef'];
type Share = Core['Share'];
type Folder = Video['LibraryFolderInput'];

export const kindNames: Record<Kind, string> = { movies: 'Films', shows: 'Series', youtube: 'YouTube channels', music: 'Music', audiobooks: 'Audiobooks', podcasts: 'Podcasts' };
const modeNames: Record<Core['LibrarySourceMode'], string> = { vault: 'Vault', native: 'Native' };

const isVideo = (k: Kind): k is Video['LibraryKind'] => k === 'movies' || k === 'shows' || k === 'youtube';

/**
 * The create errors that belong to the storage choice. The native folder
 * ones land there too: the folder is part of choosing native storage.
 */
const storageCodes = new Set(['native_disabled', 'native_admin_only', 'source_mode_not_allowed', 'native_root_unknown', 'native_folder_unsuitable', 'folder_already_bound', 'folder_overlaps_binding']);

const me = (): UserRef => {
  const u = getSession().user;
  return { id: u?.id ?? '', display_name: u?.display_name ?? '' };
};

/** Picks a user by name from the share recipients, with the caller first. */
function OwnerPicker({ label, value, onChange }: { label: string; value: UserRef; onChange: (u: UserRef) => void }) {
  const self = me();
  const [q, setQ] = useState('');
  const query = q.trim();
  const found = usePaged(
    async (cursor) => unwrap(await core.GET('/share-recipients', { params: { query: { q: query || undefined, cursor, limit: 50 } } })),
    (p) => p.items,
    [query],
  );
  // The chosen user stays listed while another name is searched.
  const options = [self, value, ...(found.items ?? [])].filter((u, i, all) => all.findIndex((x) => x.id === u.id) === i);
  return (
    <fieldset>
      <legend>{label}</legend>
      <Field label="Find a user by name">{(id) => <input id={id} type="search" maxLength={100} value={q} onChange={(e) => setQ(e.target.value)} />}</Field>
      <Field label={label}>
        {(id) => (
          <select id={id} value={value.id} onChange={(e) => onChange(options.find((u) => u.id === e.target.value) ?? self)}>
            {options.map((u) => (
              <option key={u.id} value={u.id}>
                {u.id === self.id ? `You (${plain(u.display_name)})` : plain(u.display_name)}
              </option>
            ))}
          </select>
        )}
      </Field>
      <ErrorNote error={found.error} onRetry={found.reload} />
      <LoadMore list={found} />
    </fieldset>
  );
}

function CreateLibrary({ onDone }: { onDone: (l: Library) => void }) {
  const [name, setName] = useState('');
  const [kind, setKind] = useState<Kind>('movies');
  const [owner, setOwner] = useState<UserRef>(me);
  const storageError = useId();
  const create = useAction(async () =>
    unwrap(
      await core.POST('/libraries', {
        body: { name: name.trim(), kind, source_mode: 'vault', ...(owner.id === me().id ? {} : { owner_id: owner.id }) },
      }),
    ),
  );
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const l = await create.run();
    if (!l) return;
    setName('');
    onDone(l);
  };
  const code = create.error instanceof ApiError ? create.error.code : '';
  const atStorage = storageCodes.has(code);
  return (
    <Section title="Add a library">
      <form onSubmit={(e) => void submit(e)}>
        <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        <Field label="Kind" hint="The kind decides how files are read. It cannot change later.">
          {(id, d) => (
            <select id={id} aria-describedby={d} value={kind} onChange={(e) => setKind(e.target.value as Kind)}>
              {Object.entries(kindNames).map(([k, label]) => (
                <option key={k} value={k}>
                  {label}
                </option>
              ))}
            </select>
          )}
        </Field>
        <OwnerPicker label="Owner" value={owner} onChange={setOwner} />
        <fieldset aria-describedby={atStorage ? storageError : undefined}>
          <legend>Storage</legend>
          <label className="check">
            <input type="radio" name="storage" value="vault" checked readOnly aria-invalid={atStorage || undefined} /> Vault: files are kept as encrypted objects
          </label>
          <p className="hint">Fixed when the library is created. A new library starts with no folder.</p>
          {atStorage && (
            <span id={storageError} className="field-error small" role="alert">
              {describe(code)}
            </span>
          )}
        </fieldset>
        {!atStorage && <ErrorNote error={create.error} />}
        <button type="submit" disabled={create.busy || name.trim() === ''}>
          Add library
        </button>
      </form>
    </Section>
  );
}

/** Picks a folder by walking a media root: no path is ever typed. */
function FolderPicker({ onAdd }: { onAdd: (f: Folder) => void }) {
  const roots = usePaged(
    async (cursor) => unwrap(await video.GET('/admin/media-roots', { params: { query: { cursor } } })),
    (p) => p.items,
  );
  const [root, setRoot] = useState('');
  const [path, setPath] = useState('');
  const dirs = usePaged(
    async (cursor) => (root ? unwrap(await video.GET('/admin/media-roots/{root}/directories', { params: { path: { root }, query: { path, cursor, limit: 200 } } })) : { items: [], next_cursor: null }),
    (p) => p.items,
    [root, path],
  );
  const up = path.includes('/') ? path.slice(0, path.lastIndexOf('/')) : '';
  return (
    <fieldset>
      <legend>Add a folder</legend>
      <ErrorNote error={roots.error ?? dirs.error} />
      <Field label="Media root">
        {(id) => (
          <select
            id={id}
            value={root}
            onChange={(e) => {
              setRoot(e.target.value);
              setPath('');
            }}
          >
            <option value="">Choose…</option>
            {roots.items?.map((r) => (
              <option key={r.name} value={r.name}>
                {plain(r.name)}
              </option>
            ))}
          </select>
        )}
      </Field>
      <LoadMore list={roots} />
      {root && (
        <>
          <p>
            Folder:{' '}
            <code>
              <Name>{`${root}:${path || '/'}`}</Name>
            </code>{' '}
            {path && (
              <button type="button" className="link" onClick={() => setPath(up)}>
                Up
              </button>
            )}
          </p>
          <ul className="plain">
            {dirs.items?.map((d) => (
              <li key={d.path}>
                <button type="button" className="link" onClick={() => setPath(d.path)}>
                  <Name>{d.name}</Name>
                </button>
              </li>
            ))}
          </ul>
          <LoadMore list={dirs} />{' '}
          <button type="button" className="secondary" onClick={() => onAdd({ root, path })}>
            Add this folder
          </button>
        </>
      )}
    </fieldset>
  );
}

const addFolder = (list: Folder[], f: Folder) => (list.some((x) => x.root === f.root && x.path === f.path) ? list : [...list, f]);

function FolderForm({ lib }: { lib: Video['AdminLibrary'] }) {
  const [folders, setFolders] = useState<Folder[]>(lib.folders.map((f) => ({ root: f.root, path: f.path })));
  const [saved, setSaved] = useState(false);
  const [queued, setQueued] = useState<Video['Scan']>();
  const save = useAction(async () => {
    unwrap(await video.PATCH('/admin/libraries/{library_id}', { params: { path: { library_id: lib.id } }, body: { folders } }));
    setSaved(true);
  });
  const scan = useAction(async (force: boolean) => setQueued(unwrap(await video.POST('/admin/libraries/{library_id}/scans', { params: { path: { library_id: lib.id } }, body: { force } }))));
  return (
    <>
      {folders.length === 0 ? (
        <p className="muted">No folders yet.</p>
      ) : (
        <ul className="plain">
          {folders.map((f, i) => (
            <li key={`${f.root}:${f.path}`}>
              <code>
                <Name>{`${f.root}:${f.path === '' || f.path === '.' ? '/' : f.path}`}</Name>
              </code>{' '}
              <button
                type="button"
                className="link"
                onClick={() => {
                  setFolders(folders.filter((_, j) => j !== i));
                  setSaved(false);
                }}
              >
                Remove
              </button>
            </li>
          ))}
        </ul>
      )}
      <FolderPicker
        onAdd={(f) => {
          setFolders(addFolder(folders, f));
          setSaved(false);
        }}
      />
      <ErrorNote error={save.error ?? scan.error} />
      <div className="row">
        <button type="button" disabled={save.busy || folders.length === 0} onClick={() => void save.run()}>
          Save folders
        </button>
        <button type="button" className="secondary" disabled={scan.busy} onClick={() => void scan.run(false)}>
          Scan now
        </button>
        <button type="button" className="secondary" disabled={scan.busy} title="Lifts the brakes that keep a vanished folder from deleting items" onClick={() => void scan.run(true)}>
          Forced scan
        </button>
      </div>
      {saved && (
        <p role="status" className="muted">
          Folders saved.
        </p>
      )}
      {queued && (
        <p role="status">
          Scan queued. <Link to={scanReportPath(queued.id)}>Open its report</Link>
        </p>
      )}
    </>
  );
}

/** A video library's import folders live in the video service. */
function VideoFolders({ id }: { id: string }) {
  const lib = useLoad(async () => unwrap(await video.GET('/admin/libraries/{library_id}', { params: { path: { library_id: id } } })), [id]);
  return (
    <>
      <h3>Import folders</h3>
      <ErrorNote error={lib.error} onRetry={lib.reload} />
      {lib.loading && !lib.data && <Loading />}
      {lib.data && <FolderForm key={lib.data.updated_at} lib={lib.data} />}
    </>
  );
}

/** A grantee's name; the share itself carries only the id. */
function UserName({ id }: { id: string }) {
  const u = useLoad(async () => unwrap(await video.GET('/admin/users/{user_id}', { params: { path: { user_id: id } } })), [id]);
  if (u.data) return <Name>{u.data.display_name}</Name>;
  return <span className="muted">{u.loading ? 'a user…' : 'an unknown user'}</span>;
}

function Grantee({ s }: { s: Share }) {
  return s.grantee.kind === 'everyone' || !s.grantee.user_id ? <>Everyone</> : <UserName id={s.grantee.user_id} />;
}

function Shares({ lib }: { lib: Library }) {
  const shares = usePaged(
    async (cursor) => unwrap(await core.GET('/shares', { params: { query: { library_id: lib.id, cursor, limit: 200 } } })),
    (p) => p.items,
    [lib.id],
  );
  const [revoking, setRevoking] = useState<Share>();
  const revoke = useAction(async (s: Share) => {
    try {
      unwrap(await core.DELETE('/shares/{share_id}', { params: { path: { share_id: s.id } } }));
    } catch (e) {
      // Already gone: the row must not stay on offer.
      if (e instanceof ApiError && e.status === 404) shares.reload();
      throw e;
    }
    setRevoking(undefined);
    shares.reload();
  });
  const now = useNow(60_000) * 1000;
  return (
    <>
      <h3>Shares</h3>
      <p className="muted small">The library’s owner shares it from the media pages.</p>
      <ResourceTable list={shares} caption={`Shares of ${plain(lib.name)}`} head={['Shared with', 'What', 'May', 'Expires', '']} empty="Not shared with anyone.">
        {(s) => (
          <tr key={s.id}>
            <td>
              <Grantee s={s} />
            </td>
            <td>
              {s.resource.kind === 'library' ? (
                'The whole library'
              ) : (
                <>
                  A title <code>{s.resource.id}</code>
                </>
              )}
            </td>
            <td>{s.action === 'download' ? 'View and download' : 'View'}</td>
            <td title={s.expires_at ? dateTimeMs(s.expires_at) : undefined}>{s.expires_at === null ? 'Never' : s.expires_at <= now ? <Badge tone="warn">expired</Badge> : relativeMs(s.expires_at)}</td>
            <td>
              <button type="button" className="secondary" onClick={() => setRevoking(s)}>
                Revoke
              </button>
            </td>
          </tr>
        )}
      </ResourceTable>
      {revoking && (
        <Confirm
          title="Revoke this share?"
          confirmLabel="Revoke share"
          busy={revoke.busy}
          onConfirm={() => void revoke.run(revoking)}
          onCancel={() => {
            revoke.clearError();
            setRevoking(undefined);
          }}
        >
          <p>
            <Grantee s={revoking} /> no longer sees what it gave from their next request.
          </p>
          <ErrorNote error={revoke.error} />
        </Confirm>
      )}
    </>
  );
}

function LibraryDetail({ lib, onChange, onDeleted }: { lib: Library; onChange: (l: Library) => void; onDeleted: () => void }) {
  const [name, setName] = useState(lib.name);
  const [owner, setOwner] = useState<UserRef>(lib.owner);
  const [transferring, setTransferring] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const patch = useAction(async (body: Core['LibraryPatch']) => {
    const l = unwrap(await core.PATCH('/libraries/{library_id}', { params: { path: { library_id: lib.id } }, body }));
    setTransferring(false);
    onChange(l);
  });
  const del = useAction(async () => {
    unwrap(await core.DELETE('/libraries/{library_id}', { params: { path: { library_id: lib.id } } }));
    onDeleted();
  });
  return (
    <Section title={plain(lib.name)}>
      <dl className="facts">
        <dt>Kind</dt>
        <dd>{kindNames[lib.kind]}</dd>
        <dt>Owner</dt>
        <dd>
          <Name>{lib.owner.display_name}</Name>
        </dd>
        <dt>Storage</dt>
        <dd>
          {modeNames[lib.source_mode]} <span className="muted small">(fixed when the library was created)</span>
        </dd>
      </dl>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void patch.run({ name: name.trim() });
        }}
      >
        <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        <button type="submit" disabled={patch.busy || name.trim() === '' || name.trim() === lib.name}>
          Rename
        </button>
      </form>
      {!transferring && <ErrorNote error={patch.error} />}
      <OwnerPicker label="New owner" value={owner} onChange={setOwner} />
      <div className="row">
        <button
          type="button"
          className="secondary"
          disabled={owner.id === lib.owner.id}
          onClick={() => {
            patch.clearError();
            setTransferring(true);
          }}
        >
          Transfer
        </button>
        <button
          type="button"
          className="danger"
          onClick={() => {
            del.clearError();
            setDeleting(true);
          }}
        >
          Delete library
        </button>
      </div>
      {isVideo(lib.kind) && <VideoFolders id={lib.id} />}
      <Shares lib={lib} />
      {transferring && (
        <Confirm title={`Give ${lib.name} to ${owner.display_name}?`} confirmLabel="Transfer" danger={false} busy={patch.busy} onConfirm={() => void patch.run({ owner_id: owner.id })} onCancel={() => setTransferring(false)}>
          <p>
            <Name>{owner.display_name}</Name> owns it from now on and loses any share they held on it. <Name>{lib.owner.display_name}</Name> keeps nothing of it.
          </p>
          <ErrorNote error={patch.error} />
        </Confirm>
      )}
      {deleting && (
        <Confirm title={`Delete ${lib.name}?`} confirmLabel="Delete library" phrase={lib.name} busy={del.busy} onConfirm={() => void del.run()} onCancel={() => setDeleting(false)}>
          <p>Its catalog and every share of it are removed from the server. Source files are never deleted, in an import folder or a native one.</p>
          <ErrorNote error={del.error} />
        </Confirm>
      )}
    </Section>
  );
}

export function Libraries() {
  const libs = usePaged(
    async (cursor) => unwrap(await core.GET('/libraries', { params: { query: { all: true, cursor, limit: 200 } } })),
    (p) => p.items,
  );
  const [open, setOpen] = useState<string>();
  // A new library may sort beyond the pages loaded so far.
  const [created, setCreated] = useState<Library>();
  const selected = libs.items?.find((l) => l.id === open) ?? (created?.id === open ? created : undefined);
  const names = new Map(libs.items?.map((l) => [l.id, l.name]));
  return (
    <Page title="Libraries">
      <Section title="Every library">
        <ResourceTable list={libs} caption="Libraries" head={['Name', 'Kind', 'Owner', 'Storage', '']} empty="No libraries yet.">
          {(l) => (
            <tr key={l.id}>
              <td>
                <Name>{l.name}</Name>
              </td>
              <td>{kindNames[l.kind]}</td>
              <td>
                <Name>{l.owner.display_name}</Name>
              </td>
              <td>{modeNames[l.source_mode]}</td>
              <td>
                <button type="button" className="secondary" aria-expanded={open === l.id} aria-label={`Manage ${plain(l.name)}`} onClick={() => setOpen(open === l.id ? undefined : l.id)}>
                  Manage
                </button>
              </td>
            </tr>
          )}
        </ResourceTable>
      </Section>
      {selected && (
        <LibraryDetail
          key={`${selected.id}:${selected.updated_at}`}
          lib={selected}
          onChange={(l) => {
            if (created?.id === l.id) setCreated(l);
            libs.reload();
          }}
          onDeleted={() => {
            setOpen(undefined);
            libs.reload();
          }}
        />
      )}
      <CreateLibrary
        onDone={(l) => {
          setCreated(l);
          setOpen(l.id);
          libs.reload();
        }}
      />
      <VideoScans names={names} />
      <AudioScans />
    </Page>
  );
}
