import { useState, type FormEvent } from 'react';
import { api, ApiError, unwrap, uuid, type Schemas } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, Loading, Name, NotAvailable, Page, plain, Section, Table } from '../components/ui';
import { bytes, dateTime } from '../format';
import { useAction, useLoad } from '../hooks';

type Mode = Schemas['PodcastSourceMode'];
const LABEL = /^[a-z0-9][a-z0-9-]{0,62}$/;
const HEX32 = /^[0-9a-f]{32}$/;

/** Builds the create body for a mode, leaving out fields the mode forbids. */
export function sourceBody(f: { id: string; library: string; title: string; mode: Mode; feed: string; feedOrigin: string; mediaOrigins: string; ports: string }): Schemas['PodcastSourceCreate'] {
  const body: Schemas['PodcastSourceCreate'] = { id: f.id, library_id: f.library, title: f.title.trim(), mode: f.mode };
  if (f.mode !== 'bundle') body.feed = f.feed.trim();
  if (f.mode === 'strict') {
    body.feed_origin = f.feedOrigin.trim();
    const m = f.mediaOrigins.split(',').map((s) => s.trim()).filter(Boolean);
    if (m.length) body.media_origins = m;
  }
  if (f.mode === 'public') {
    const p = f.ports.split(',').map((s) => Number(s.trim())).filter((n) => Number.isInteger(n) && n > 0);
    if (p.length) body.allow_ports = p;
  }
  return body;
}

function Subscribe({ libraries, onCreated }: { libraries: string[]; onCreated: () => void }) {
  const [f, setF] = useState({ id: '', library: libraries[0] ?? '', title: '', mode: 'public' as Mode, feed: '', feedOrigin: '', mediaOrigins: '', ports: '' });
  const [key, setKey] = useState(uuid);
  const [done, setDone] = useState('');
  const act = useAction(async (body: Schemas['PodcastSourceCreate'], k: string) => unwrap(await api.POST('/admin/podcasts/sources', { body, params: { header: { 'Idempotency-Key': k } } })));
  const set = (k: keyof typeof f) => (e: { target: { value: string } }) => setF({ ...f, [k]: e.target.value });
  const valid = LABEL.test(f.id) && f.library && f.title.trim() && (f.mode === 'bundle' || /^https:\/\/\S+$/.test(f.feed.trim())) && (f.mode !== 'strict' || f.feedOrigin.trim());
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setDone('');
    const r = await act.run(sourceBody(f), key);
    if (r) {
      setDone(`Subscribed to ${plain(r.title)}.`);
      setKey(uuid());
      setF({ ...f, id: '', title: '', feed: '' });
      onCreated();
    }
  };
  const unavailable = act.error instanceof ApiError && act.error.notAvailable;
  return (
    <form onSubmit={submit} aria-label="Subscribe to a podcast">
      <div className="form-grid">
        <Field label="Source id">{(id) => <input id={id} value={f.id} onChange={set('id')} required maxLength={63} />}</Field>
        <Field label="Title">{(id) => <input id={id} value={f.title} onChange={set('title')} required maxLength={200} />}</Field>
        <Field label="Library">
          {(id) => (
            <select id={id} value={f.library} onChange={set('library')}>
              {libraries.map((l) => (
                <option key={l}>{l}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Mode" hint="public: ordinary HTTPS feed; strict: qualified strict-mTLS publisher; bundle: offline bundles only.">
          {(id, hint) => (
            <select id={id} aria-describedby={hint} value={f.mode} onChange={set('mode')}>
              <option value="public">public</option>
              <option value="strict">strict</option>
              <option value="bundle">bundle</option>
            </select>
          )}
        </Field>
        {f.mode !== 'bundle' && <Field label="Feed URL">{(id) => <input id={id} type="url" value={f.feed} onChange={set('feed')} placeholder="https://" required />}</Field>}
        {f.mode === 'strict' && (
          <>
            <Field label="Feed origin">{(id) => <input id={id} value={f.feedOrigin} onChange={set('feedOrigin')} required />}</Field>
            <Field label="Media origins" hint="Comma-separated origin ids.">
              {(id, hint) => <input id={id} aria-describedby={hint} value={f.mediaOrigins} onChange={set('mediaOrigins')} />}
            </Field>
          </>
        )}
        {f.mode === 'public' && (
          <Field label="Extra HTTPS ports" hint="Optional, comma-separated; 443 is always allowed.">
            {(id, hint) => <input id={id} aria-describedby={hint} value={f.ports} onChange={set('ports')} inputMode="numeric" />}
          </Field>
        )}
      </div>
      <button type="submit" disabled={act.busy || !valid}>
        Subscribe
      </button>
      {done && (
        <p className="notice notice-ok" role="status">
          {done}
        </p>
      )}
      {unavailable ? <NotAvailable what="Subscribing from the console" /> : <ErrorNote error={act.error} />}
    </form>
  );
}

function DeleteSource({ source, onDone }: { source: Schemas['PodcastSource']; onDone: () => void }) {
  const [asking, setAsking] = useState(false);
  const act = useAction(async () => unwrap(await api.DELETE('/admin/podcasts/sources/{id}', { params: { path: { id: source.id } } })));
  if (source.managed_by === 'config') return <span className="muted small">in configuration</span>;
  return (
    <>
      <button type="button" className="danger-outline" onClick={() => setAsking(true)}>
        Unsubscribe
      </button>
      {asking && (
        <Confirm
          title={`Stop collecting ${source.title}?`}
          confirmLabel="Unsubscribe"
          busy={act.busy}
          onCancel={() => setAsking(false)}
          onConfirm={async () => {
            if ((await act.run()) !== undefined) {
              setAsking(false);
              onDone();
            }
          }}
        >
          <p>Already imported episodes remain.</p>
          <ErrorNote error={act.error} />
        </Confirm>
      )}
    </>
  );
}

function Editions() {
  const [episode, setEpisode] = useState('');
  const [query, setQuery] = useState('');
  const list = useLoad(async () => (query ? unwrap(await api.GET('/admin/episodes/{id}/editions', { params: { path: { id: query } } })) : undefined), [query]);
  const [pending, setPending] = useState<Schemas['EpisodeEdition']>();
  const act = useAction(async (edition_id: string) => unwrap(await api.POST('/admin/episodes/{id}/edition', { params: { path: { id: query } }, body: { edition_id } })));
  return (
    <>
      <form
        className="form-row"
        aria-label="Look up episode editions"
        onSubmit={(e) => {
          e.preventDefault();
          setQuery(episode);
        }}
      >
        <Field label="Episode id" hint="32 hexadecimal characters, from the listener app or the API.">
          {(id, hint) => <input id={id} aria-describedby={hint} className="mono" value={episode} onChange={(e) => setEpisode(e.target.value.trim().toLowerCase())} />}
        </Field>
        <button type="submit" className="secondary" disabled={!HEX32.test(episode)}>
          Show editions
        </button>
      </form>
      {query && list.error instanceof ApiError && list.error.status === 404 ? (
        <p className="muted">No episode with that id.</p>
      ) : (
        <ErrorNote error={list.error ?? act.error} />
      )}
      {list.data && (
        <Table caption="Editions of the episode" head={['Edition', 'Codec', 'Duration', 'Available', '']}>
          {list.data.editions.map((ed) => (
            <tr key={ed.edition_id}>
              <td className="mono small">{ed.edition_id}</td>
              <td>{ed.codec}</td>
              <td>{Math.round(ed.duration_ms / 1000)} s</td>
              <td>{ed.available ? 'yes' : 'no'}</td>
              <td>
                {ed.current ? (
                  <Badge tone="ok">current</Badge>
                ) : (
                  ed.available && (
                    <button type="button" className="secondary" onClick={() => setPending(ed)}>
                      Make current
                    </button>
                  )
                )}
              </td>
            </tr>
          ))}
        </Table>
      )}
      {pending && (
        <Confirm
          title="Approve this edition?"
          confirmLabel="Make current"
          danger={false}
          busy={act.busy}
          onCancel={() => setPending(undefined)}
          onConfirm={async () => {
            await act.run(pending.edition_id);
            setPending(undefined);
            list.reload();
          }}
        >
          <p>Listeners get this edition from now on. Saved positions are not changed.</p>
        </Confirm>
      )}
    </>
  );
}

export function Podcasts() {
  const sources = useLoad(async () => unwrap(await api.GET('/admin/podcasts/sources')));
  const status = useLoad(async () => unwrap(await api.GET('/admin/podcast-sources')));
  const runs = useLoad(async () => unwrap(await api.GET('/admin/podcast-runs')));
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')));
  const libraries = [...new Set(scans.data?.scans.map((s) => s.library_id))].sort();
  return (
    <Page title="Podcasts">
      <Section title="Subscribe">{scans.data ? <Subscribe libraries={libraries} onCreated={sources.reload} /> : <Loading />}</Section>
      <Section title="Subscriptions">
        {sources.notAvailable ? (
          <NotAvailable what="The subscription list" />
        ) : (
          <>
            <ErrorNote error={sources.error} />
            <Table caption="Podcast subscriptions" head={['Source', 'Library', 'Mode', 'Feed', 'Last success', '']}>
              {sources.data?.sources.map((s) => (
                <tr key={s.id}>
                  <td>
                    <Name>{s.title}</Name>
                    <div className="muted small mono">{s.id}</div>
                  </td>
                  <td>{s.library_id}</td>
                  <td>
                    <Badge tone={s.mode === 'strict' ? 'ok' : 'neutral'}>{s.mode}</Badge>
                  </td>
                  <td className="mono small">{s.feed ? <Name>{s.feed}</Name> : '—'}</td>
                  <td>{s.last_success_at ?? 'never'}</td>
                  <td>
                    <DeleteSource source={s} onDone={sources.reload} />
                  </td>
                </tr>
              ))}
            </Table>
          </>
        )}
      </Section>
      <Section title="Sources and failures">
        <ErrorNote error={status.error} />
        <Table caption="Podcast source diagnostics" head={['Source', 'Library', 'Online', 'Generation', 'Last success', 'Blocked', 'Pending', 'Storage']}>
          {status.data?.sources.map((s) => (
            <tr key={s.source_id}>
              <td className="mono">{s.source_id}</td>
              <td>{s.library_id}</td>
              <td>{s.online ? 'yes' : 'no'}</td>
              <td>{s.generation}</td>
              <td>{dateTime(s.last_success_unix)}</td>
              <td>{s.blocked_episodes ? <Badge tone="warn">{s.blocked_episodes}</Badge> : 0}</td>
              <td>{s.pending_episodes}</td>
              <td>
                {bytes(s.library_bytes)} / {bytes(s.library_limit_bytes)}
              </td>
            </tr>
          ))}
        </Table>
      </Section>
      <Section title="Import runs">
        <ErrorNote error={runs.error} />
        <Table caption="Recent podcast import runs" head={['Committed', 'Source', 'Batch', 'Generation']}>
          {runs.data?.runs.map((r) => (
            <tr key={`${r.source_id}-${r.batch_id}`}>
              <td>{dateTime(r.committed_unix)}</td>
              <td className="mono">{r.source_id}</td>
              <td className="mono small">{r.batch_id}</td>
              <td>{r.generation}</td>
            </tr>
          ))}
        </Table>
      </Section>
      <Section title="Edition approvals">
        <Editions />
      </Section>
    </Page>
  );
}
