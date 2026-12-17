import { Fragment } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { Badge, ErrorNote, Loading, NotAvailable, Page, Section, Stat, Table } from '../components/ui';
import { bytes, count, isoToUnix, relative, span } from '../format';
import { useLoad, useNow } from '../hooks';

/** "8.0" from "ffmpeg version 8.0 Copyright …"; the whole line otherwise. */
export function ffmpegShort(line: string): string {
  const m = /^ffmpeg version (\S+)/.exec(line);
  return m ? m[1]! : line;
}

/** Share of the cache in use, 0–100. */
export function usage(used: number, limit: number): number {
  return limit > 0 ? Math.min(100, Math.round((used / limit) * 100)) : 0;
}

function Usage({ used, limit, label }: { used: number; limit: number; label: string }) {
  const pct = usage(used, limit);
  const tone = pct >= 95 ? 'bad' : pct >= 85 ? 'warn' : '';
  return (
    <>
      <p className="small">
        {label}: {bytes(used)} of {bytes(limit)} ({pct} %)
      </p>
      <div className={`bar${tone ? ` bar-${tone}` : ''}`} aria-hidden="true">
        <span style={{ width: `${pct}%` }} />
      </div>
    </>
  );
}

/** The slowest answer and the mean, from a route's latency histogram. */
export function latency(r: Schemas['RouteMetrics']): string {
  if (r.count === 0) return '—';
  return `${Math.round(r.latency_ms.sum / r.count)} ms mean, ${Math.round(r.latency_ms.max)} ms max`;
}

/** Answers with a 5xx status. */
export function serverErrors(r: Schemas['RouteMetrics']): number {
  return Object.entries(r.status).reduce((n, [code, c]) => (code.startsWith('5') ? n + c : n), 0);
}

function Metrics() {
  const m = useLoad(async () => unwrap(await api.GET('/admin/metrics')));
  const routes = Object.entries(m.data?.routes ?? {}).sort((a, b) => b[1].count - a[1].count);
  const counters = Object.entries(m.data?.counters ?? {}).sort((a, b) => a[0].localeCompare(b[0]));
  return (
    <Section
      title="Requests since start"
      actions={
        <button type="button" className="secondary" onClick={m.reload} disabled={m.loading}>
          Refresh
        </button>
      }
    >
      <ErrorNote error={m.error} onRetry={m.reload} />
      {m.loading && !m.data && <Loading />}
      {m.data && (
        <>
          <Table caption="Requests by route" head={['Route', 'Requests', 'Server errors', 'Time to answer']} empty="No requests yet.">
            {routes.map(([name, r]) => (
              <tr key={name}>
                <td className="mono small">{name}</td>
                <td className="num">{count(r.count)}</td>
                <td className="num">{serverErrors(r) > 0 ? <Badge tone="bad">{count(serverErrors(r))}</Badge> : 0}</td>
                <td>{latency(r)}</td>
              </tr>
            ))}
          </Table>
          {counters.length > 0 && (
            <>
              <h3>Counters</h3>
              <dl className="facts">
                {counters.map(([k, v]) => (
                  <Fragment key={k}>
                    <dt className="mono small">{k}</dt>
                    <dd>{count(v)}</dd>
                  </Fragment>
                ))}
              </dl>
            </>
          )}
        </>
      )}
    </Section>
  );
}

export function System() {
  const sys = useLoad(async () => unwrap(await api.GET('/admin/system')));
  const now = useNow(30000);
  const s = sys.data;
  const t = s?.transcode;
  if (sys.notAvailable) {
    return (
      <Page title="System">
        <NotAvailable what="This page" />
        <p className="muted">The video side’s version, worker and counts are on the overview.</p>
      </Page>
    );
  }
  return (
    <Page
      title="System"
      actions={
        <button type="button" className="secondary" onClick={sys.reload} disabled={sys.loading}>
          Refresh
        </button>
      }
    >
      {sys.loading && !s && <Loading />}
      <ErrorNote error={sys.error} onRetry={sys.reload} />
      {s && (
        <>
          <Section title="Server">
            <div className="stats">
              <Stat label="Version" value={s.server.version} />
              <Stat label="Build" value={<span className="mono small">{s.server.revision}</span>} />
              <Stat label="Go" value={s.server.go_version.replace(/^go/, '')} />
              <Stat label="ffmpeg" value={t?.ffmpeg_version ? ffmpegShort(t.ffmpeg_version) : 'not available'} tone={t && t.enabled && !t.available ? 'warn' : undefined} />
              <Stat label="Uptime" value={span(s.server.uptime_seconds)} />
              <Stat label="Platform" value={s.server.platform} />
            </div>
            <dl className="facts">
              <dt>Started</dt>
              <dd>
                {s.server.started_at.replace('T', ' ').replace('Z', ' UTC')} ({relative(isoToUnix(s.server.started_at), now)})
              </dd>
              {s.server.modified && (
                <>
                  <dt>Source</dt>
                  <dd>
                    <Badge tone="warn">built from modified sources</Badge>
                  </dd>
                </>
              )}
              <dt>State folder</dt>
              <dd className="mono">{s.config.state_dir}</dd>
              <dt>Exchange folder</dt>
              <dd className="mono">{s.config.exchange_dir || '—'}</dd>
              <dt>Scratch folder</dt>
              <dd className="mono">{s.config.scratch_dir}</dd>
              <dt>Podcasts</dt>
              <dd>{s.config.podcasts ? `${s.config.podcasts.sources} collector${s.config.podcasts.sources === 1 ? '' : 's'}, store limit ${bytes(s.config.podcasts.max_bytes)}` : 'not configured'}</dd>
            </dl>
          </Section>
          <Section title="Audio transcode cache">
            {!t ? (
              <p className="notice notice-info" role="status">
                Downloads and transcoding are not served by this server.
              </p>
            ) : !t.enabled ? (
              <p className="notice notice-info" role="status">
                Transcoding is not configured: downloads are served as originals.
              </p>
            ) : (
              <>
                {!t.available && (
                  <p className="notice notice-warn" role="status">
                    The encoder is unavailable: the server serves originals only.
                  </p>
                )}
                <Usage used={t.cache_used_bytes} limit={t.cache_limit_bytes} label="Cache in use" />
                <div className="stats">
                  <Stat label="Entries" value={count(t.cache_entries)} />
                  <Stat label="Disk free" value={bytes(t.cache_free_bytes)} />
                  <Stat label="Workers" value={t.workers} />
                  <Stat label="Live streams" value={t.live_streams} />
                </div>
                <p className="muted small">
                  Formats: {t.codec} (lossy), {t.lossless} (lossless){t.uncached_original_only ? '; uncached profiles are not streamed live' : ''}.
                </p>
              </>
            )}
          </Section>
          <Metrics />
        </>
      )}
    </Page>
  );
}
