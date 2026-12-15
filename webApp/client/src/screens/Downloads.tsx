import { TranscodeSettings } from './TranscodeSettings';
import { useState } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { Badge, ErrorNote, Field, Loading, NotAvailable, Page, Section, Stat, Table } from '../components/ui';
import { bytes } from '../format';
import { useLoad } from '../hooks';

type JobState = Schemas['TranscodeJobState'];
type DownloadState = Schemas['DownloadState'];

const jobStates: JobState[] = ['queued', 'running', 'done', 'failed', 'cancelled'];
const downloadStates: DownloadState[] = ['queued', 'transcoding', 'ready', 'failed', 'stale'];

function tone(s: string): 'ok' | 'warn' | 'bad' | 'info' | 'neutral' {
  if (s === 'done' || s === 'ready') return 'ok';
  if (s === 'failed') return 'bad';
  if (s === 'stale' || s === 'cancelled') return 'warn';
  if (s === 'running' || s === 'transcoding') return 'info';
  return 'neutral';
}

function Transcodes({ refresh }: { refresh: number }) {
  const [state, setState] = useState<JobState | ''>('');
  const [cursor, setCursor] = useState<string>();
  const t = useLoad(async () => unwrap(await api.GET('/admin/transcodes', { params: { query: { ...(state ? { state } : {}), ...(cursor ? { cursor } : {}), limit: 50 } } })), [state, cursor, refresh]);
  if (t.notAvailable) return <NotAvailable what="Transcoding status" />;
  const d = t.data;
  return (
    <>
      {t.loading && !d && <Loading />}
      <ErrorNote error={t.error} onRetry={t.reload} />
      {d && (
        <div className="stats">
          <Stat label="Workers" value={d.workers} />
          <Stat label="Running" value={d.running} />
          <Stat label="Queued" value={d.queued} />
          <Stat label="Cache used" value={`${bytes(d.cache.used_bytes)} / ${bytes(d.cache.limit_bytes)}`} tone={d.cache.limit_bytes && d.cache.used_bytes / d.cache.limit_bytes > 0.9 ? 'warn' : undefined} />
          <Stat label="Cache entries" value={d.cache.entries} />
          <Stat label="Pinned for downloads" value={bytes(d.cache.pinned_bytes)} />
          <Stat label="Cache disk free" value={bytes(d.cache.free_bytes)} />
          <Stat label="Live streams" value={`${d.live_streams.active} / ${d.live_streams.limit}`} />
          <Stat label="Encoder" value={d.encoder.available ? `${d.encoder.codec} + ${d.encoder.lossless}` : 'original only'} tone={d.encoder.available ? undefined : 'bad'} />
        </div>
      )}
      {d && !d.encoder.available && (
        <p className="notice notice-bad" role="alert">
          Transcoding is unavailable, so only original files are served: {d.encoder.error || 'no reason reported'}
        </p>
      )}
      {d?.uncached_original_only && <p className="muted small">Uncached profiles are not streamed live; clients wait for the cache or play the original.</p>}
      <div className="form-row">
        <Field label="Job state">
          {(id) => (
            <select
              id={id}
              value={state}
              onChange={(e) => {
                setCursor(undefined);
                setState(e.target.value as JobState | '');
              }}
            >
              <option value="">all</option>
              {jobStates.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          )}
        </Field>
      </div>
      <Table caption="Transcode jobs" head={['Requested', 'Kind', 'Item', 'Profile', 'Reason', 'State', 'Output', 'Failure']}>
        {d?.jobs.map((j) => (
          <tr key={j.id}>
            <td>{j.requested_at}</td>
            <td>{j.kind}</td>
            <td className="mono small">{j.item_id}</td>
            <td>{j.profile}</td>
            <td>{j.reason}</td>
            <td>
              <Badge tone={tone(j.state)}>{j.state}</Badge>
            </td>
            <td>{bytes(j.output_bytes)}</td>
            <td>{j.failure_code ?? ''}</td>
          </tr>
        ))}
      </Table>
      {d?.next_cursor && (
        <button type="button" className="secondary" onClick={() => setCursor(d.next_cursor)}>
          Next page
        </button>
      )}
    </>
  );
}

function DownloadsList() {
  const [state, setState] = useState<DownloadState | ''>('');
  const [account, setAccount] = useState('');
  const [cursor, setCursor] = useState<string>();
  const list = useLoad(
    async () => unwrap(await api.GET('/admin/downloads', { params: { query: { ...(state ? { state } : {}), ...(account ? { account } : {}), ...(cursor ? { cursor } : {}), limit: 50 } } })),
    [state, account, cursor],
  );
  if (list.notAvailable) return <NotAvailable what="The download list" />;
  return (
    <>
      <div className="form-row">
        <Field label="State">
          {(id) => (
            <select
              id={id}
              value={state}
              onChange={(e) => {
                setCursor(undefined);
                setState(e.target.value as DownloadState | '');
              }}
            >
              <option value="">all</option>
              {downloadStates.map((s) => (
                <option key={s}>{s}</option>
              ))}
            </select>
          )}
        </Field>
        <Field label="Account id">
          {(id) => (
            <input
              id={id}
              value={account}
              onChange={(e) => {
                setCursor(undefined);
                setAccount(e.target.value.trim());
              }}
            />
          )}
        </Field>
      </div>
      {list.loading && !list.data && <Loading />}
      <ErrorNote error={list.error} onRetry={list.reload} />
      <Table caption="Device downloads" head={['Updated', 'Account', 'Device', 'Kind', 'Profile', 'State', 'Files', 'Size']}>
        {list.data?.downloads.map((d) => (
          <tr key={d.id}>
            <td>{d.updated_at}</td>
            <td>{d.account_id}</td>
            <td className="mono small">{d.device_id.slice(0, 8)}…</td>
            <td>{d.kind}</td>
            <td>{d.profile}</td>
            <td>
              <Badge tone={tone(d.state)}>{d.state}</Badge>
            </td>
            <td>
              {d.files_ready}/{d.files_total} ready, {d.confirmed_files} held
            </td>
            <td>{bytes(d.bytes)}</td>
          </tr>
        ))}
      </Table>
      {list.data?.next_cursor && (
        <button type="button" className="secondary" onClick={() => setCursor(list.data?.next_cursor)}>
          Next page
        </button>
      )}
    </>
  );
}

export function Downloads() {
  const [refresh, setRefresh] = useState(0);
  return (
    <Page title="Downloads & transcoding">
      <Section title="Transcoding">
        <Transcodes refresh={refresh} />
      </Section>
      <TranscodeSettings refreshStats={() => setRefresh(n => n + 1)} />
      <Section title="Downloads and device holdings">
        <DownloadsList />
      </Section>
    </Page>
  );
}
