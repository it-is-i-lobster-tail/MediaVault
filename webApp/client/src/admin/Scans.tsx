import { useState } from 'react';
import { api, unwrap, video, type Schemas, type Video } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, Loading, Name, Page, ResourceTable, Section, Table } from '../components/ui';
import { count, dateTimeMs, isoToUnix, relative, relativeMs } from '../format';
import { useAction, useLoad, usePaged } from '../hooks';
import { Link } from '../router';

type Scan = Video['Scan'];

export const scanTone = (s: Scan['state']) => (s === 'done' ? 'ok' : s === 'failed' ? 'bad' : s === 'cancelled' ? 'warn' : 'info');

export const scanReportPath = (id: string) => `/admin/libraries/scans/${encodeURIComponent(id)}`;

/** The video service's scans, newest first; `names` maps library ids to names. */
export function VideoScans({ names }: { names: Map<string, string> }) {
  const scans = usePaged(
    async (cursor) => unwrap(await video.GET('/admin/scans', { params: { query: { cursor, limit: 50 } } })),
    (p) => p.items,
  );
  return (
    <Section
      title="Recent video scans"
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
              <Link to={scanReportPath(s.id)}>{s.entry_counts ? `${s.entry_counts.error} errors, ${s.entry_counts.warning} warnings` : 'Open'}</Link>
            </td>
          </tr>
        )}
      </ResourceTable>
    </Section>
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
        <Link to="/admin/libraries">Libraries</Link>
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

const failures: Record<string, string> = {
  manifest_rejected: 'the indexer’s manifest was refused',
  media_mount_or_content_mismatch: 'the media folder is not the one the catalog was built from',
  manifest_requires_removal_approval: 'the scan would remove items and waits for approval',
  catalog_database_write_failed: 'the catalog could not be written',
};

function minutes(ms: number): string {
  const s = Math.round(ms / 1000);
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

type Unmatched = Schemas['UnmatchedTrack'];

/**
 * Tracks whose file changed so much that the scan could not tell which
 * known track it replaces. Linking carries listeners' progress, bookmarks
 * and playlist entries over to the new file.
 */
function UnmatchedTracks({ library }: { library: string }) {
  const [pick, setPick] = useState<{ track: Unmatched; candidate: Schemas['LinkCandidate'] }>();
  const list = usePaged(
    async (cursor) => unwrap(await api.GET('/admin/libraries/{id}/unmatched', { params: { path: { id: library }, query: { ...(cursor ? { cursor } : {}), limit: 50 } } })),
    (p) => p.tracks,
    [library],
  );
  const link = useAction(async (track: string, replaces: string) => {
    unwrap(await api.POST('/admin/libraries/{id}/links', { params: { path: { id: library } }, body: { track_id: track, replaces_track_id: replaces } }));
    setPick(undefined);
    list.reload();
  });
  return (
    <>
      <ResourceTable list={list} caption={`Unmatched tracks in ${library}`} head={['New file', 'Length', 'May replace']} empty="Every track is matched.">
        {(t) => (
          <tr key={t.track_id}>
            <td>
              <Name>{t.title || t.path}</Name>
              <div className="muted small">
                <Name>{[t.artist, t.album].filter(Boolean).join(' · ') || t.path}</Name>
              </div>
            </td>
            <td className="num">{minutes(t.duration_ms)}</td>
            <td>
              {t.candidates.length === 0 && <span className="muted">no earlier track looks like it</span>}
              {t.candidates.map((c) => (
                <div key={c.track_id}>
                  <button type="button" className="link" onClick={() => setPick({ track: t, candidate: c })}>
                    <Name>{c.title}</Name>
                  </button>{' '}
                  <span className="muted small">
                    {minutes(c.duration_ms)}, last seen {relative(isoToUnix(c.last_seen_at))}
                  </span>
                </div>
              ))}
            </td>
          </tr>
        )}
      </ResourceTable>
      {pick && (
        <Confirm
          title="Link these tracks?"
          confirmLabel="Link"
          danger={false}
          busy={link.busy}
          onConfirm={() => void link.run(pick.track.track_id, pick.candidate.track_id)}
          onCancel={() => {
            link.clearError();
            setPick(undefined);
          }}
        >
          <p>
            <Name>{pick.track.title || pick.track.path}</Name> takes over the progress, bookmarks and playlist entries of <Name>{pick.candidate.title}</Name>. This cannot be undone here.
          </p>
          <ErrorNote error={link.error} />
        </Confirm>
      )}
    </>
  );
}

/** The last catalog the indexer handed the server for each music, audiobook and podcast folder. */
export function AudioScans() {
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')).scans);
  const [open, setOpen] = useState<string>();
  if (scans.notAvailable) return null;
  return (
    <Section
      title="Music and audiobook scans"
      actions={
        <button type="button" className="secondary" onClick={scans.reload} disabled={scans.loading}>
          Refresh
        </button>
      }
    >
      <ErrorNote error={scans.error} onRetry={scans.reload} />
      {scans.loading && !scans.data && <Loading />}
      {scans.data && (
        <Table caption="Last accepted scan per library folder" head={['Library', 'Media', 'Folder', 'Accepted', 'Files', 'Result', '']} empty="No scan has been accepted yet.">
          {scans.data.map((s) => (
            <tr key={`${s.library_id}/${s.media_kind}/${s.root}`}>
              <td>
                <Name>{s.library_id}</Name>
              </td>
              <td>{s.media_kind || '—'}</td>
              <td>{s.root}</td>
              <td>{s.accepted_at_ns ? relative(s.accepted_at_ns / 1e9) : 'never'}</td>
              <td className="num">{count(s.files)}</td>
              <td>
                {s.failure_code ? <Badge tone="bad">{failures[s.failure_code] ?? s.failure_code}</Badge> : s.file_errors > 0 ? <Badge tone="warn">{count(s.file_errors)} unreadable</Badge> : <Badge tone="ok">ok</Badge>}
                {s.overflow_files > 0 && <span className="muted small"> {count(s.overflow_files)} over the limit</span>}
              </td>
              <td>
                {s.root === 'primary' && s.media_kind !== '' && (
                  <button type="button" className="secondary" aria-expanded={open === s.library_id} onClick={() => setOpen(open === s.library_id ? undefined : s.library_id)}>
                    Unmatched tracks
                  </button>
                )}
              </td>
            </tr>
          ))}
        </Table>
      )}
      {open && (
        <>
          <h3>
            Unmatched tracks in <Name>{open}</Name>
          </h3>
          <UnmatchedTracks library={open} />
        </>
      )}
    </Section>
  );
}
