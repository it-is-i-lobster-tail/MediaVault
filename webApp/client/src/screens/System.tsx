import { api, unwrap, type Schemas } from '../api/client';
import { Badge, ErrorNote, Loading, Name, NotAvailable, Page, Section, Stat, Table } from '../components/ui';
import { bytes, count, isoToUnix, relative, span } from '../format';
import { useLoad, useNow } from '../hooks';

const countNames: Record<string, [string, string]> = {
  books: ['book', 'books'],
  music_tracks: ['music track', 'music tracks'],
  music_albums: ['album', 'albums'],
  podcast_shows: ['podcast show', 'podcast shows'],
  podcast_episodes: ['episode', 'episodes'],
};

export function countLabel(c: { kind: string; count: number }): string {
  const [one, many] = countNames[c.kind] ?? [c.kind, c.kind];
  return `${count(c.count)} ${c.count === 1 ? one : many}`;
}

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

function backupTone(b: Schemas['AdminSystem']['backup']): 'warn' | 'bad' | undefined {
  if (b.age_seconds === null) return 'warn';
  if (b.age_seconds > 4 * b.interval_seconds) return 'bad';
  return b.age_seconds > 2 * b.interval_seconds ? 'warn' : undefined;
}

export function System() {
  const sys = useLoad(async () => unwrap(await api.GET('/admin/system')));
  const now = useNow(30000);
  const s = sys.data;
  const t = s?.transcode;
  return (
    <Page
      title="System"
      actions={
        <button type="button" className="secondary" onClick={sys.reload} disabled={sys.loading}>
          Refresh
        </button>
      }
    >
      {sys.notAvailable ? (
        <NotAvailable what="The system overview" />
      ) : (
        <>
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
                  {s.server.build_time && (
                    <>
                      <dt>Source time</dt>
                      <dd>{s.server.build_time}</dd>
                    </>
                  )}
                  {t?.ffmpeg_version && (
                    <>
                      <dt>ffmpeg</dt>
                      <dd className="mono small">{t.ffmpeg_version}</dd>
                    </>
                  )}
                  {s.server.modified && (
                    <>
                      <dt>Source</dt>
                      <dd>
                        <Badge tone="warn">built from modified sources</Badge>
                      </dd>
                    </>
                  )}
                </dl>
              </Section>
              <div className="grid-2">
                <Section title="Backup">
                  {s.backup.last_backup_at === null && (
                    <p className="notice notice-warn" role="status">
                      No backup has been recorded.
                    </p>
                  )}
                  <div className="stats">
                    <Stat label="Last backup" value={s.backup.age_seconds === null ? 'never' : `${span(s.backup.age_seconds)} ago`} tone={backupTone(s.backup)} />
                    <Stat label="Interval" value={span(s.backup.interval_seconds)} />
                    <Stat label="Backup volume free" value={bytes(s.backup.free_bytes)} />
                  </div>
                  {s.backup.last_backup_at && <p className="muted small">Last backup at {s.backup.last_backup_at.replace('T', ' ').replace('Z', ' UTC')}.</p>}
                </Section>
                <Section title="Transcode cache">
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
                          The encoder is unavailable: the server runs in original-only mode.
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
              </div>
              <Section title="Libraries">
                <Table caption="Libraries and their media" head={['Library', 'Media', 'Roots', 'Items']} empty="No libraries.">
                  {s.libraries.map((l) => (
                    <tr key={l.id}>
                      <td>
                        <Name>{l.id}</Name>
                      </td>
                      <td>{l.kinds.length ? l.kinds.join(', ') : 'podcasts only'}</td>
                      <td className="mono small">
                        {l.roots.length ? (
                          l.roots.map((r) => (
                            <div key={r}>
                              <Name>{r}</Name>
                            </div>
                          ))
                        ) : (
                          <span className="muted">—</span>
                        )}
                      </td>
                      <td>{l.counts.length ? l.counts.map(countLabel).join(' · ') : <span className="muted">empty</span>}</td>
                    </tr>
                  ))}
                </Table>
              </Section>
              <Section title="Database">
                <div className="stats">
                  <Stat label="Schema" value={s.database.schema} />
                  <Stat label="Size" value={bytes(s.database.size_bytes)} />
                  <Stat label="Write-ahead log" value={bytes(s.database.wal_bytes)} />
                  <Stat label="Unused pages" value={bytes(s.database.free_bytes)} />
                  <Stat label="State volume free" value={bytes(s.database.state_free_bytes)} />
                </div>
                <h3>Migration ledger</h3>
                <Table caption="Applied database migrations" head={['Module', 'Version', 'Name', 'Applied']}>
                  {s.database.migrations.map((m) => (
                    <tr key={`${m.module}-${m.version}`}>
                      <td>{m.module}</td>
                      <td className="num">{m.version}</td>
                      <td>{m.name}</td>
                      <td>{m.applied_at.replace('T', ' ').replace('Z', ' UTC')}</td>
                    </tr>
                  ))}
                </Table>
              </Section>
              <Section title="Configuration">
                <p className="muted small">A summary of the running configuration. Secrets, keys and certificate contents are never shown.</p>
                <div className="grid-2">
                  <dl className="facts">
                    <dt>Server name</dt>
                    <dd className="mono">{s.config.server_name}</dd>
                    <dt>Listen</dt>
                    <dd className="mono">{s.config.listen}</dd>
                    <dt>Connections</dt>
                    <dd>
                      {s.config.max_connections} open, {s.config.max_new_connections_per_second} new per second
                    </dd>
                    <dt>Enrollment</dt>
                    <dd>
                      {s.config.enrollment ? (
                        <span className="mono">
                          {s.config.enrollment.listen} (phones dial {s.config.enrollment.enroll_address})
                        </span>
                      ) : (
                        'not configured'
                      )}
                    </dd>
                    <dt>Podcasts</dt>
                    <dd>{s.config.podcasts ? `${s.config.podcasts.sources} source${s.config.podcasts.sources === 1 ? '' : 's'}, store limit ${bytes(s.config.podcasts.max_bytes)}` : 'not configured'}</dd>
                  </dl>
                  <dl className="facts">
                    <dt>State</dt>
                    <dd className="mono">{s.config.state_dir}</dd>
                    <dt>Backups</dt>
                    <dd className="mono">{s.config.backup_dir}</dd>
                    <dt>Exchange</dt>
                    <dd className="mono">{s.config.exchange_dir || '—'}</dd>
                    <dt>Scratch</dt>
                    <dd className="mono">{s.config.scratch_dir}</dd>
                    <dt>TLS</dt>
                    <dd className="mono">{s.config.tls_dir}</dd>
                  </dl>
                </div>
              </Section>
            </>
          )}
        </>
      )}
    </Page>
  );
}
