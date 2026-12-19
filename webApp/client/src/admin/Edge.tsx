import { useState, type ReactNode } from 'react';
import { core, unwrap, type Core } from '../api/client';
import { Badge, Confirm, CopyButton, ErrorNote, Field, LoadMore, Loading, Page, Section } from '../components/ui';
import { count, dateTimeMs, relative, relativeMs } from '../format';
import { useAction, useLoad, useNow, usePaged } from '../hooks';
import { Cache } from './edge/Cache';
import { Placements } from './edge/Placements';
import { Search } from './edge/Search';
import { usePolicy } from './edge/policy';
import { Services } from './edge/Services';

type EdgeRow = Core['Edge'];
type Code = Pick<Core['EnrolmentCode'], 'code' | 'expires_at'>;

/** An edge that has not reported for this long is flagged (it polls far more often). */
export const NOT_REPORTING_MS = 2 * 60 * 1000;

/** Tickets and passes allow 60 s of clock difference; warn at half of it (ruling 18.12). */
export const CLOCK_WARN_MS = 30 * 1000;

/** The spec's rule for an objects URL (https, a host, nothing after it), checked before sending. */
export function objectUrlOk(raw: string): boolean {
  if (raw.length > 255 || raw.includes('?') || raw.includes('#')) return false;
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' && u.hostname !== '' && u.username === '' && u.password === '' && u.pathname === '/';
  } catch {
    return false;
  }
}

const edgePage = async (cursor?: string) => unwrap(await core.GET('/admin/edges', { params: { query: { cursor, limit: 10 } } }));

function Health({ e, nowMs }: { e: EdgeRow; nowMs: number }) {
  if (e.state === 'pending') return <Badge tone="info">pending</Badge>;
  if (e.state === 'revoked')
    return (
      <>
        <Badge tone="bad">revoked</Badge> <span className="muted small">The server refuses this edge&apos;s credential, also when the server revoked it by itself after an old credential was reused. Make a new enrolment code to enrol it again, or delete it.</span>
      </>
    );
  const silent = !e.last_seen_at || nowMs - e.last_seen_at > NOT_REPORTING_MS;
  const syncing = e.applied_revision === null || e.applied_revision < e.policy_revision;
  return (
    <>
      <Badge tone="ok">active</Badge> {silent && <Badge tone="warn">not reporting</Badge>} {syncing && <Badge tone="info">syncing</Badge>}
    </>
  );
}

/**
 * The enrolment code lives only in this component's state: never stored,
 * routed or logged, so a reload loses it and a new one has to be made.
 */
function OneTimeCode({ code, onDone }: { code: Code; onDone: () => void }) {
  return (
    <div className="notice notice-warn" role="status">
      <p>
        <strong>Enrolment code, shown once:</strong> <code className="mono">{code.code}</code> <CopyButton text={code.code} label="Copy code" />
      </p>
      <p className="small">
        Valid until {dateTimeMs(code.expires_at)} ({relativeMs(code.expires_at)}). Enter it on the edge now; it is not shown again.
      </p>
      <button type="button" className="secondary" onClick={onDone}>
        Done
      </button>
    </div>
  );
}

function Offset({ ms }: { ms: number | null | undefined }) {
  if (ms === null || ms === undefined) return <>not measured yet</>;
  const text = `${ms > 0 ? '+' : ''}${(ms / 1000).toFixed(1)} s${ms > 0 ? ' (edge ahead)' : ms < 0 ? ' (edge behind)' : ''}`;
  if (Math.abs(ms) <= CLOCK_WARN_MS) return <>{text}</>;
  return (
    <>
      {text} <Badge tone="warn">clock off</Badge> <span className="small">Over 30 s apart: fix the edge&apos;s time (NTP) before tickets start failing at 60 s.</span>
    </>
  );
}

/** Name and objects URL, for adding an edge and for changing one. */
function EdgeForm({ initial, label, busy, error, note, onSubmit }: { initial?: EdgeRow; label: string; busy: boolean; error: Error | undefined; note?: ReactNode; onSubmit: (body: Core['EdgeCreate']) => void }) {
  const [name, setName] = useState(initial?.name ?? '');
  const [url, setUrl] = useState(initial?.object_url ?? '');
  const [badUrl, setBadUrl] = useState(false);
  return (
    <form
      noValidate
      onSubmit={(ev) => {
        ev.preventDefault();
        const ok = objectUrlOk(url.trim());
        setBadUrl(!ok);
        if (ok) onSubmit({ name: name.trim(), object_url: url.trim() });
      }}
    >
      <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(ev) => setName(ev.target.value)} />}</Field>
      <Field label="Objects URL" hint="The https address of the edge's objects name, with nothing after the host (no path, query or fragment).">
        {(id, d) => <input id={id} type="url" required aria-describedby={d} aria-invalid={badUrl || undefined} maxLength={255} value={url} onChange={(ev) => setUrl(ev.target.value)} />}
      </Field>
      {badUrl && (
        <p className="notice notice-bad" role="alert">
          The objects URL must be https with a host and nothing after it, such as https://objects.example.org.
        </p>
      )}
      {note}
      <ErrorNote error={error} />
      <button type="submit" disabled={busy || name.trim() === '' || url.trim() === ''}>
        {label}
      </button>
    </form>
  );
}

function Details({ e, onChange }: { e: EdgeRow; onChange: () => void }) {
  const save = useAction(async (body: Core['EdgeUpdate']) => {
    unwrap(await core.PATCH('/admin/edges/{edge_id}', { params: { path: { edge_id: e.id } }, body }));
    onChange();
  });
  return <EdgeForm initial={e} label="Save" busy={save.busy} error={save.error} onSubmit={(b) => void save.run(b)} />;
}

function EdgeCard({ row, onCode, onGone }: { row: EdgeRow; onCode: (c: Code) => void; onGone: () => void }) {
  // The list may leave out the last report; the edge itself carries it.
  const one = useLoad(async () => unwrap(await core.GET('/admin/edges/{edge_id}', { params: { path: { edge_id: row.id } } })), [row.id]);
  const e = one.data ?? row;
  const policy = usePolicy(row.id);
  const changed = () => {
    one.reload();
    policy.reload();
  };
  const nowMs = useNow(30000) * 1000;
  const [asking, setAsking] = useState<'code' | 'delete'>();
  const newCode = useAction(async () => {
    const c = unwrap(await core.POST('/admin/edges/{edge_id}/enrolment-code', { params: { path: { edge_id: e.id } } }));
    setAsking(undefined);
    // The edge has a new id from here on; the list carries it.
    onCode(c);
  });
  const del = useAction(async () => {
    unwrap(await core.DELETE('/admin/edges/{edge_id}', { params: { path: { edge_id: e.id } } }));
    setAsking(undefined);
    onGone();
  });
  return (
    <Section title={e.name}>
      <ErrorNote error={one.error} onRetry={one.reload} />
      <p>
        <Health e={e} nowMs={nowMs} />
      </p>
      <dl className="facts">
        <dt>Objects URL</dt>
        <dd className="mono">{e.object_url}</dd>
        <dt>Created</dt>
        <dd>{dateTimeMs(e.created_at)}</dd>
        <dt>Enrolled</dt>
        <dd>{e.enrolled_at ? dateTimeMs(e.enrolled_at) : 'not yet'}</dd>
        <dt>Last seen</dt>
        <dd title={dateTimeMs(e.last_seen_at)}>{e.last_seen_at ? relative(e.last_seen_at / 1000, nowMs / 1000) : 'never'}</dd>
        <dt>Version</dt>
        <dd>{e.version ?? '—'}</dd>
        <dt>Policy</dt>
        <dd>
          revision {count(e.policy_revision)}, edge applied {e.applied_revision === null ? 'none yet' : count(e.applied_revision)}
        </dd>
        <dt>Clock</dt>
        <dd>
          <Offset ms={e.status?.clock_offset_ms} />
        </dd>
      </dl>
      {e.state !== 'revoked' && <Details key={`${e.name}|${e.object_url}`} e={e} onChange={one.reload} />}
      {e.state !== 'revoked' && <Services edgeId={e.id} policy={policy} onSaved={changed} />}
      {e.state !== 'revoked' && <Placements edge={e} policy={policy} onSaved={changed} />}
      {e.state === 'active' && e.status && <Cache edge={e} policy={policy.data} onRefresh={one.reload} onPurged={changed} />}
      {e.state === 'active' && e.status && <Search edge={e} policy={policy.data} onChanged={changed} />}
      <div className="row">
        <button type="button" className="secondary" onClick={() => setAsking('code')}>
          New enrolment code
        </button>{' '}
        <button type="button" className="danger" onClick={() => setAsking('delete')}>
          Revoke and delete
        </button>
      </div>
      {asking === 'code' && (
        <Confirm title="Make a new enrolment code?" confirmLabel="Make code" busy={newCode.busy} onConfirm={() => void newCode.run()} onCancel={() => setAsking(undefined)}>
          <p>The edge's current credential stops working at once; it has to enrol again with the new code.</p>
          <ErrorNote error={newCode.error} />
        </Confirm>
      )}
      {asking === 'delete' && (
        <Confirm title={`Revoke and delete ${e.name}?`} confirmLabel="Revoke and delete" phrase={e.name} busy={del.busy} onConfirm={() => void del.run()} onCancel={() => setAsking(undefined)}>
          <p>The server refuses the edge and everything that comes through it at once. Nothing on this server is deleted.</p>
          <ErrorNote error={del.error} />
        </Confirm>
      )}
    </Section>
  );
}

function AddEdge({ onCreated }: { onCreated: (c: Code) => void }) {
  const create = useAction(async (body: Core['EdgeCreate']) => {
    const made = unwrap(await core.POST('/admin/edges', { body }));
    onCreated({ code: made.code, expires_at: made.expires_at });
  });
  return (
    <Section title="Add edge">
      <EdgeForm
        label="Add edge"
        busy={create.busy}
        error={create.error}
        note={<p className="muted small">The edge starts with every service off. This version runs at most one edge.</p>}
        onSubmit={(b) => void create.run(b)}
      />
    </Section>
  );
}

export function Edge() {
  const edges = usePaged(edgePage, (p) => p.items);
  const [code, setCode] = useState<Code>();
  const live = edges.items?.some((e) => e.state !== 'revoked') ?? true;
  const shown = (c: Code) => {
    setCode(c);
    edges.reload();
  };
  return (
    <Page title="Edge">
      {code && <OneTimeCode code={code} onDone={() => setCode(undefined)} />}
      <ErrorNote error={edges.error} onRetry={edges.reload} />
      {edges.loading && !edges.items && <Loading />}
      {edges.items?.length === 0 && <p className="muted">No edge yet.</p>}
      {edges.items?.map((e) => (
        <EdgeCard key={e.id} row={e} onCode={shown} onGone={edges.reload} />
      ))}
      <LoadMore list={edges} />
      {!live && <AddEdge onCreated={shown} />}
    </Page>
  );
}
