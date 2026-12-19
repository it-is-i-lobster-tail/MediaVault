import { api, unwrap, video } from '../api/client';
import { Badge, ErrorNote, Loading, Name, Page, Section, Stat, Table } from '../components/ui';
import { bytes, count, relativeMs } from '../format';
import { useLoad } from '../hooks';
import { Link } from '../router';
import { scanReportPath } from './Scans';

function span(ms: number): string {
  const m = Math.floor(ms / 60000);
  if (m < 60) return `${m} min`;
  const h = Math.floor(m / 60);
  return h < 48 ? `${h} h` : `${Math.floor(h / 24)} d`;
}

function VideoStatus() {
  const st = useLoad(async () => unwrap(await video.GET('/admin/status')));
  const s = st.data;
  return (
    <Section
      title="Video"
      actions={
        <button type="button" className="secondary" onClick={st.reload} disabled={st.loading}>
          Refresh
        </button>
      }
    >
      {st.loading && !s && <Loading />}
      <ErrorNote error={st.error} onRetry={st.reload} />
      {s && (
        <>
          {!s.worker.reachable && (
            <p className="notice notice-bad" role="alert">
              The media worker cannot be reached{s.worker.error ? `: ${s.worker.error}` : ''}. Scans cannot probe files and nothing can be played as HLS.
            </p>
          )}
          <div className="stats">
            <Stat label="Version" value={s.version} />
            <Stat label="Uptime" value={span(s.uptime_ms)} />
            <Stat label="Users" value={count(s.counts.users)} />
            <Stat label="Video libraries" value={count(s.counts.libraries)} />
            <Stat label="Files" value={count(s.counts.files)} />
            <Stat label="Films" value={count(s.counts.items.movie)} />
            <Stat label="Series" value={count(s.counts.items.series)} />
            <Stat label="Episodes" value={count(s.counts.items.episode)} />
            <Stat label="Videos" value={count(s.counts.items.video)} />
            <Stat label="Media worker" value={s.worker.reachable ? (s.worker.version ?? 'up') : 'down'} tone={s.worker.reachable ? 'ok' : 'bad'} />
          </div>
          <h3>Running scans</h3>
          <Table caption="Running video scans" head={['Library', 'Trigger', 'Started', '']} empty="No scan is running.">
            {s.running_scans.map((sc) => (
              <tr key={sc.id}>
                <td>
                  <Name>{sc.library_id}</Name>
                </td>
                <td>{sc.trigger}</td>
                <td>{relativeMs(sc.started_at ?? sc.created_at)}</td>
                <td>
                  <Link to={scanReportPath(sc.id)}>Report</Link>
                </td>
              </tr>
            ))}
          </Table>
          <h3>Downloads</h3>
          {s.downloads.enabled ? (
            <div className="stats">
              <Stat label="Live grants" value={count(s.downloads.live_grants)} />
              <Stat label="Preparing" value={count(s.downloads.preparing_grants)} />
              <Stat label="Encodes" value={`${s.downloads.running_encodes ?? 0} of ${s.downloads.max_encodes ?? 0}`} />
              <Stat label="Encode-ahead cache" value={`${bytes(s.downloads.cache_bytes ?? 0)} of ${bytes(s.downloads.cache_max_bytes ?? 0)}`} />
            </div>
          ) : (
            <p className="muted">Video downloads are off on this server.</p>
          )}
        </>
      )}
    </Section>
  );
}

function AudioStatus() {
  const st = useLoad(async () => unwrap(await api.GET('/admin/status')));
  const s = st.data;
  return (
    <Section title="Music, audiobooks and podcasts">
      {st.notAvailable ? (
        <p className="muted">
          <Badge>off</Badge> This server runs without music, audiobooks and podcasts.
        </p>
      ) : (
        <>
          {st.loading && !s && <Loading />}
          <ErrorNote error={st.error} onRetry={st.reload} />
          {s && (
            <div className="stats">
              <Stat label="Active streams" value={count(s.active_streams)} />
              <Stat label="State volume free" value={bytes(s.state_free_bytes)} />
              <Stat label="Refused requests" value={count(s.denied_requests)} />
              <Stat label="Progress conflicts" value={count(s.progress_conflicts)} />
              <Stat label="Failed stream writes" value={count(s.stream_write_failures)} tone={s.stream_write_failures > 0 ? 'warn' : undefined} />
            </div>
          )}
        </>
      )}
    </Section>
  );
}

export function Dashboard() {
  return (
    <Page title="Overview">
      <VideoStatus />
      <AudioStatus />
    </Page>
  );
}
