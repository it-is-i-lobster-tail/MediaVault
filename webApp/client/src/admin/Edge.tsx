import { useState, type FormEvent } from 'react';
import { core, unwrap, type Core } from '../api/client';
import { Badge, Confirm, CopyButton, ErrorNote, Field, LoadMore, Loading, Page, Section } from '../components/ui';
import { count, dateTimeMs, relative, relativeMs } from '../format';
import { useAction, useLoad, useNow, usePaged } from '../hooks';

type EdgeRow = Core['Edge'];
type Code = Core['EnrolmentCode'];

/** An edge that has not reported for this long is flagged (it polls far more often). */
export const NOT_REPORTING_MS = 2 * 60 * 1000;

const edgePage = async (cursor?: string) => unwrap(await core.GET('/admin/edges', { params: { query: { cursor, limit: 10 } } }));

function Health({ e, nowMs }: { e: EdgeRow; nowMs: number }) {
  if (e.state === 'pending') return <Badge tone="info">pending</Badge>;
  if (e.state === 'revoked') return <Badge tone="bad">revoked</Badge>;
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

function Details({ e, onChange }: { e: EdgeRow; onChange: () => void }) {
  const [name, setName] = useState(e.name);
  const [url, setUrl] = useState(e.object_url);
  const save = useAction(async () => {
    unwrap(await core.PATCH('/admin/edges/{edge_id}', { params: { path: { edge_id: e.id } }, body: { name: name.trim(), object_url: url.trim() } }));
    onChange();
  });
  return (
    <form
      onSubmit={(ev) => {
        ev.preventDefault();
        void save.run();
      }}
    >
      <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(ev) => setName(ev.target.value)} />}</Field>
      <Field label="Objects URL" hint="The https address of the edge's objects name.">
        {(id, d) => <input id={id} type="url" required aria-describedby={d} maxLength={255} value={url} onChange={(ev) => setUrl(ev.target.value)} />}
      </Field>
      <ErrorNote error={save.error} />
      <button type="submit" disabled={save.busy || name.trim() === ''}>
        Save
      </button>
    </form>
  );
}

function EdgeCard({ row, onCode, onGone }: { row: EdgeRow; onCode: (c: Code) => void; onGone: () => void }) {
  // The list may leave out the last report; the edge itself carries it.
  const one = useLoad(async () => unwrap(await core.GET('/admin/edges/{edge_id}', { params: { path: { edge_id: row.id } } })), [row.id]);
  const e = one.data ?? row;
  const nowMs = useNow(30000) * 1000;
  const [asking, setAsking] = useState<'code' | 'delete'>();
  const newCode = useAction(async () => {
    const c = unwrap(await core.POST('/admin/edges/{edge_id}/enrolment-code', { params: { path: { edge_id: e.id } } }));
    setAsking(undefined);
    onCode(c);
    one.reload();
  });
  const del = useAction(async () => {
    unwrap(await core.DELETE('/admin/edges/{edge_id}', { params: { path: { edge_id: e.id } } }));
    setAsking(undefined);
    onGone();
  });
  const indexes = e.status?.indexes ?? [];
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
        <dt>Search sync</dt>
        <dd>{indexes.length === 0 ? 'no report yet' : indexes.map((i) => `${i.index}: ${i.lag === 0 ? 'up to date' : `${count(i.lag)} behind`}`).join('; ')}</dd>
      </dl>
      <Details key={`${e.name}|${e.object_url}`} e={e} onChange={one.reload} />
      <ErrorNote error={newCode.error ?? del.error} />
      <div className="row">
        {e.state !== 'revoked' && (
          <button type="button" className="secondary" onClick={() => setAsking('code')}>
            New enrolment code
          </button>
        )}{' '}
        <button type="button" className="danger" onClick={() => setAsking('delete')}>
          Revoke and delete
        </button>
      </div>
      {asking === 'code' && (
        <Confirm title="Make a new enrolment code?" confirmLabel="Make code" busy={newCode.busy} onConfirm={() => void newCode.run()} onCancel={() => setAsking(undefined)}>
          <p>The edge's current credential stops working at once; it has to enrol again with the new code.</p>
        </Confirm>
      )}
      {asking === 'delete' && (
        <Confirm title={`Revoke and delete ${e.name}?`} confirmLabel="Revoke and delete" phrase={e.name} busy={del.busy} onConfirm={() => void del.run()} onCancel={() => setAsking(undefined)}>
          <p>The server refuses the edge and everything that comes through it at once. Nothing on this server is deleted.</p>
        </Confirm>
      )}
    </Section>
  );
}

function AddEdge({ onCreated }: { onCreated: (c: Code) => void }) {
  const [name, setName] = useState('');
  const [url, setUrl] = useState('');
  const create = useAction(async () => unwrap(await core.POST('/admin/edges', { body: { name: name.trim(), object_url: url.trim() } })));
  const submit = async (ev: FormEvent) => {
    ev.preventDefault();
    const made = await create.run();
    if (made) onCreated({ code: made.code, expires_at: made.expires_at });
  };
  return (
    <Section title="Add edge">
      <form onSubmit={submit}>
        <Field label="Name">{(id) => <input id={id} required maxLength={100} value={name} onChange={(ev) => setName(ev.target.value)} />}</Field>
        <Field label="Objects URL" hint="The https address of the edge's objects name, with no path.">
          {(id, d) => <input id={id} type="url" required aria-describedby={d} maxLength={255} value={url} onChange={(ev) => setUrl(ev.target.value)} />}
        </Field>
        <p className="muted small">The edge starts with every service off. This version runs at most one edge.</p>
        <ErrorNote error={create.error} />
        <button type="submit" disabled={create.busy || name.trim() === '' || url.trim() === ''}>
          Add edge
        </button>
      </form>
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
        <EdgeCard key={e.id} row={e} onCode={setCode} onGone={edges.reload} />
      ))}
      <LoadMore list={edges} />
      {!live && <AddEdge onCreated={shown} />}
    </Page>
  );
}
