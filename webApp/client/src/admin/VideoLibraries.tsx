import { useState, type FormEvent } from 'react';
import { unwrap, video, type Video } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, LoadMore, Loading, Name, Page, ResourceTable, Section } from '../components/ui';
import { dateTimeMs, relativeMs } from '../format';
import { useAction, useLoad, usePaged } from '../hooks';
import { Link } from '../router';
import { useVideoLibraries } from './Users';

type Library = Video['AdminLibrary'];
type Folder = Video['LibraryFolderInput'];
type Scan = Video['Scan'];

const kindNames: Record<Video['LibraryKind'], string> = { movies: 'Films', shows: 'Series', youtube: 'YouTube channels' };

const scanTone = (s: Scan['state']) => (s === 'done' ? 'ok' : s === 'failed' ? 'bad' : s === 'cancelled' ? 'warn' : 'info');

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
                {r.name}
              </option>
            ))}
          </select>
        )}
      </Field>
      <LoadMore list={roots} />
      {root && (
        <>
          <p>
            Folder: <code>{root}:{path || '/'}</code>{' '}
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

function FolderList({ folders, onRemove }: { folders: Folder[]; onRemove: (i: number) => void }) {
  if (folders.length === 0) return <p className="muted">No folders yet.</p>;
  return (
    <ul className="plain">
      {folders.map((f, i) => (
        <li key={`${f.root}:${f.path}`}>
          <code>
            {f.root}:{f.path === '' || f.path === '.' ? '/' : f.path}
          </code>{' '}
          <button type="button" className="link" onClick={() => onRemove(i)}>
            Remove
          </button>
        </li>
      ))}
    </ul>
  );
}

const addFolder = (list: Folder[], f: Folder) => (list.some((x) => x.root === f.root && x.path === f.path) ? list : [...list, f]);

function CreateLibrary({ onDone }: { onDone: () => void }) {
  const [name, setName] = useState('');
  const [kind, setKind] = useState<Video['LibraryKind']>('movies');
  const [folders, setFolders] = useState<Folder[]>([]);
  const create = useAction(async () => {
    unwrap(await video.POST('/admin/libraries', { body: { name: name.trim(), kind, folders } }));
    setName('');
    setFolders([]);
    onDone();
  });
  return (
    <Section title="Add a video library">
      <form
        onSubmit={(e: FormEvent) => {
          e.preventDefault();
          void create.run();
        }}
      >
        <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
        <Field label="Kind" hint="The kind decides how file names are read. It cannot change later.">
          {(id, d) => (
            <select id={id} aria-describedby={d} value={kind} onChange={(e) => setKind(e.target.value as Video['LibraryKind'])}>
              {Object.entries(kindNames).map(([k, label]) => (
                <option key={k} value={k}>
                  {label}
                </option>
              ))}
            </select>
          )}
        </Field>
        <FolderList folders={folders} onRemove={(i) => setFolders(folders.filter((_, j) => j !== i))} />
        <FolderPicker onAdd={(f) => setFolders(addFolder(folders, f))} />
        <ErrorNote error={create.error} />
        <button type="submit" disabled={create.busy || name.trim() === '' || folders.length === 0}>
          Add library
        </button>
      </form>
    </Section>
  );
}

function LibraryCard({ lib, onChange }: { lib: Library; onChange: () => void }) {
  const [name, setName] = useState(lib.name);
  const [folders, setFolders] = useState<Folder[]>(lib.folders.map((f) => ({ root: f.root, path: f.path })));
  const [deleting, setDeleting] = useState(false);
  const [queued, setQueued] = useState<Scan>();
  const save = useAction(async () => {
    unwrap(await video.PATCH('/admin/libraries/{library_id}', { params: { path: { library_id: lib.id } }, body: { name: name.trim(), folders } }));
    onChange();
  });
  const scan = useAction(async (force: boolean) => setQueued(unwrap(await video.POST('/admin/libraries/{library_id}/scans', { params: { path: { library_id: lib.id } }, body: { force } }))));
  const del = useAction(async () => {
    unwrap(await video.DELETE('/admin/libraries/{library_id}', { params: { path: { library_id: lib.id } } }));
    onChange();
  });
  return (
    <Section title={`${lib.name} (${kindNames[lib.kind]}, owner ${lib.owner_name})`}>
      <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(e) => setName(e.target.value)} />}</Field>
      <FolderList folders={folders} onRemove={(i) => setFolders(folders.filter((_, j) => j !== i))} />
      <FolderPicker onAdd={(f) => setFolders(addFolder(folders, f))} />
      <ErrorNote error={save.error ?? scan.error ?? del.error} />
      <div className="row">
        <button type="button" disabled={save.busy || name.trim() === '' || folders.length === 0} onClick={() => void save.run()}>
          Save
        </button>
        <button type="button" className="secondary" disabled={scan.busy} onClick={() => void scan.run(false)}>
          Scan now
        </button>
        <button type="button" className="secondary" disabled={scan.busy} title="Lifts the brakes that keep a vanished folder from deleting items" onClick={() => void scan.run(true)}>
          Forced scan
        </button>
        <button type="button" className="danger" onClick={() => setDeleting(true)}>
          Delete
        </button>
      </div>
      {queued && (
        <p role="status">
          Scan queued. <Link to={`/admin/video/scans/${encodeURIComponent(queued.id)}`}>Open its report</Link>
        </p>
      )}
      {deleting && (
        <Confirm title={`Delete ${lib.name}?`} confirmLabel="Delete library" phrase={lib.name} busy={del.busy} onConfirm={() => void del.run()} onCancel={() => setDeleting(false)}>
          <p>Its items, progress and artwork are removed from the server. The media files are not touched.</p>
        </Confirm>
      )}
    </Section>
  );
}

function Scans({ names }: { names: Map<string, string> }) {
  const scans = usePaged(
    async (cursor) => unwrap(await video.GET('/admin/scans', { params: { query: { cursor, limit: 50 } } })),
    (p) => p.items,
  );
  return (
    <Section
      title="Recent scans"
      actions={
        <button type="button" className="secondary" onClick={scans.reload}>
          Refresh
        </button>
      }
    >
      <ResourceTable list={scans} caption="Recent scans" head={['Library', 'State', 'Started by', 'When', 'Files', 'Report']} empty="No scans yet.">
        {(s) => (
          <tr key={s.id}>
            <td>
              <Name>{names.get(s.library_id) ?? s.library_id}</Name>
            </td>
            <td>
              <Badge tone={scanTone(s.state)}>{s.state}</Badge>
            </td>
            <td>{s.trigger}</td>
            <td title={dateTimeMs(s.started_at ?? s.created_at)}>{relativeMs(s.started_at ?? s.created_at)}</td>
            <td>
              {s.files_seen} seen, {s.files_added} added, {s.files_removed} removed
            </td>
            <td>
              <Link to={`/admin/video/scans/${encodeURIComponent(s.id)}`}>
                {s.entry_counts ? `${s.entry_counts.error} errors, ${s.entry_counts.warning} warnings` : 'Open'}
              </Link>
            </td>
          </tr>
        )}
      </ResourceTable>
    </Section>
  );
}

export function VideoLibraries() {
  const libs = useVideoLibraries();
  // Names are unique per owner only, so the owner tells two apart.
  const names = new Map(libs.items?.map((l) => [l.id, `${l.name} (${l.owner_name})`]));
  return (
    <Page title="Video libraries">
      <ErrorNote error={libs.error} onRetry={libs.reload} />
      {libs.loading && !libs.items && <Loading />}
      {libs.items?.map((l) => (
        <LibraryCard key={`${l.id}:${l.updated_at}`} lib={l} onChange={libs.reload} />
      ))}
      {libs.items?.length === 0 && <p className="muted">No video libraries yet.</p>}
      <LoadMore list={libs} />
      <CreateLibrary onDone={libs.reload} />
      <Scans names={names} />
    </Page>
  );
}

export function ScanReport({ id }: { id: string }) {
  const scan = useLoad(async () => unwrap(await video.GET('/admin/scans/{scan_id}', { params: { path: { scan_id: id } } })), [id]);
  const [severity, setSeverity] = useState<Video['ScanEntrySeverity'] | ''>('');
  const entries = usePaged(
    async (cursor) => unwrap(await video.GET('/admin/scans/{scan_id}/entries', { params: { path: { scan_id: id }, query: { cursor, limit: 200, severity: severity || undefined } } })),
    (p) => p.items,
    [id, severity],
  );
  const cancel = useAction(async () => {
    unwrap(await video.POST('/admin/scans/{scan_id}/cancel', { params: { path: { scan_id: id } } }));
    scan.reload();
  });
  const s = scan.data;
  return (
    <Page
      title="Scan report"
      actions={
        <button
          type="button"
          className="secondary"
          onClick={() => {
            scan.reload();
            entries.reload();
          }}
        >
          Refresh
        </button>
      }
    >
      <p>
        <Link to="/admin/video">Video libraries</Link>
      </p>
      <ErrorNote error={scan.error ?? cancel.error} onRetry={scan.reload} />
      {s && (
        <Section title="Summary">
          <p>
            <Badge tone={scanTone(s.state)}>{s.state}</Badge> started by {s.trigger}, {relativeMs(s.started_at ?? s.created_at)}
            {s.finished_at ? `, finished ${relativeMs(s.finished_at)}` : ''}.
          </p>
          <p>
            Files: {s.files_seen} seen, {s.files_added} added, {s.files_changed} changed, {s.files_removed} removed. Items: {s.items_added} added, {s.items_removed} removed.
          </p>
          {s.error && <p className="notice notice-bad">{s.error}</p>}
          {(s.state === 'queued' || s.state === 'running') && (
            <button type="button" className="secondary" disabled={cancel.busy} onClick={() => void cancel.run()}>
              Cancel scan
            </button>
          )}
        </Section>
      )}
      <Section title="Entries">
        <Field label="Show">
          {(fid) => (
            <select id={fid} value={severity} onChange={(e) => setSeverity(e.target.value as typeof severity)}>
              <option value="">Everything</option>
              <option value="error">Errors</option>
              <option value="warning">Warnings</option>
              <option value="info">Notes</option>
            </select>
          )}
        </Field>
        <ResourceTable list={entries} caption="Scan entries" head={['Severity', 'Code', 'Path', 'Message']} empty="Nothing to report.">
          {(e) => (
            <tr key={e.id}>
              <td>
                <Badge tone={e.severity === 'error' ? 'bad' : e.severity === 'warning' ? 'warn' : 'neutral'}>{e.severity}</Badge>
              </td>
              <td>
                <code>{e.code}</code>
              </td>
              <td>
                <Name>{e.rel_path}</Name>
              </td>
              <td>
                <Name>{e.message}</Name>
              </td>
            </tr>
          )}
        </ResourceTable>
      </Section>
    </Page>
  );
}
