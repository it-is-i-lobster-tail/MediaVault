import { useState } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { Badge, Confirm, ErrorNote, Loading, Name, NotAvailable, Page, Section, Table } from '../components/ui';
import { count, isoToUnix, relative } from '../format';
import { useAction, useLoad } from '../hooks';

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
  const list = useLoad(async () => unwrap(await api.GET('/admin/libraries/{id}/unmatched', { params: { path: { id: library }, query: { limit: 50 } } })), [library]);
  const link = useAction(async (track: string, replaces: string) => {
    unwrap(await api.POST('/admin/libraries/{id}/links', { params: { path: { id: library } }, body: { track_id: track, replaces_track_id: replaces } }));
    setPick(undefined);
    list.reload();
  });
  return (
    <>
      <ErrorNote error={list.error ?? link.error} onRetry={list.reload} />
      {list.loading && !list.data && <Loading />}
      {list.data && (
        <Table caption={`Unmatched tracks in ${library}`} head={['New file', 'Length', 'May replace']} empty="Every track is matched.">
          {list.data.tracks.map((t) => (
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
          ))}
        </Table>
      )}
      {list.data?.next_cursor && <p className="muted small">More tracks are waiting; they appear as these are linked.</p>}
      {pick && (
        <Confirm title="Link these tracks?" confirmLabel="Link" danger={false} busy={link.busy} onConfirm={() => void link.run(pick.track.track_id, pick.candidate.track_id)} onCancel={() => setPick(undefined)}>
          <p>
            <Name>{pick.track.title || pick.track.path}</Name> takes over the progress, bookmarks and playlist entries of <Name>{pick.candidate.title}</Name>. This cannot be undone here.
          </p>
        </Confirm>
      )}
    </>
  );
}

export function AudioLibraries() {
  const sys = useLoad(async () => unwrap(await api.GET('/admin/system')));
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')).scans);
  const [open, setOpen] = useState<string>();
  if (sys.notAvailable) {
    return (
      <Page title="Music and audiobooks">
        <NotAvailable what="This page" />
      </Page>
    );
  }
  const reload = () => {
    sys.reload();
    scans.reload();
  };
  return (
    <Page
      title="Music and audiobooks"
      actions={
        <button type="button" className="secondary" onClick={reload} disabled={sys.loading || scans.loading}>
          Refresh
        </button>
      }
    >
      <ErrorNote error={sys.error ?? scans.error} onRetry={reload} />
      {sys.loading && !sys.data && <Loading />}
      {sys.data && (
        <Section title="Libraries">
          <p className="muted small">These libraries come from the server’s configuration file. Who may use each one is set per user, under Users.</p>
          <Table caption="Music, audiobook and podcast libraries" head={['Library', 'Media', 'Folders', 'Items', '']} empty="No libraries are configured.">
            {sys.data.libraries.map((l) => (
              <tr key={l.id}>
                <td>
                  <Name>{l.id}</Name>
                </td>
                <td>{l.kinds.length ? l.kinds.join(', ') : 'podcasts only'}</td>
                <td className="mono small">
                  {l.roots.map((r) => (
                    <div key={r}>
                      <Name>{r}</Name>
                    </div>
                  ))}
                </td>
                <td>{l.counts.length ? l.counts.map(countLabel).join(' · ') : <span className="muted">empty</span>}</td>
                <td>
                  {l.roots.length > 0 && (
                    <button type="button" className="secondary" aria-expanded={open === l.id} onClick={() => setOpen(open === l.id ? undefined : l.id)}>
                      Unmatched tracks
                    </button>
                  )}
                </td>
              </tr>
            ))}
          </Table>
          {open && (
            <>
              <h3>
                Unmatched tracks in <Name>{open}</Name>
              </h3>
              <UnmatchedTracks library={open} />
            </>
          )}
        </Section>
      )}
      {scans.data && (
        <Section title="Last scans">
          <p className="muted small">The indexer scans each folder and hands the server a catalog; this is the last one the server took for each.</p>
          <Table caption="Last accepted scan per library folder" head={['Library', 'Media', 'Folder', 'Accepted', 'Files', 'Result']} empty="No scan has been accepted yet.">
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
              </tr>
            ))}
          </Table>
        </Section>
      )}
    </Page>
  );
}
