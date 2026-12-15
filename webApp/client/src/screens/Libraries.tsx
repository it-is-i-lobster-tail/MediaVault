import { useState } from 'react';
import { api, ApiError, unwrap, type Schemas } from '../api/client';
import { Badge, Confirm, CopyButton, ErrorNote, Loading, Name, NotAvailable, Page, plain, Section, Table } from '../components/ui';
import { dateTime } from '../format';
import { useAction, useLoad } from '../hooks';

type Scan = Schemas['AdminScan'];
type Library = Schemas['AdminLibrary'];

export function removalCommand(library: string, digest: string): string {
  return `neptone-api approve-removal -library ${library} -digest ${digest}`;
}

function ScanButton({ id }: { id: string }) {
  const [msg, setMsg] = useState('');
  const act = useAction(async () => unwrap(await api.POST('/admin/libraries/{id}/scan', { params: { path: { id } } })));
  return (
    <span className="inline">
      <button
        type="button"
        className="secondary"
        disabled={act.busy}
        onClick={async () => {
          setMsg('');
          const r = await act.run();
          if (r) setMsg(`Scan queued (${r.state}).`);
        }}
      >
        Scan now
      </button>
      <span role="status" className="small">
        {msg}
        {act.error instanceof ApiError && act.error.notAvailable ? 'On-demand scans are not available on this server; the API imports new manifests every minute.' : ''}
      </span>
      {act.error && !(act.error instanceof ApiError && act.error.notAvailable) && <ErrorNote error={act.error} />}
    </span>
  );
}

function PendingRemoval({ library, digest, detail }: { library: string; digest?: string; detail?: string }) {
  return (
    <div className="notice notice-warn">
      <strong>A manifest that removes items is waiting for approval.</strong> {detail}
      <p className="small">
        Removal approval is an offline operation: stop and fence the API, inspect the manifest, then run this on the API host and start the API again.
      </p>
      {digest ? (
        <p className="inline">
          <code className="mono">{removalCommand(library, digest)}</code> <CopyButton text={removalCommand(library, digest)} label="Copy command" />
        </p>
      ) : (
        <p className="small">
          <code>neptone-api approve-removal -library {library} -digest &lt;manifest SHA-256&gt;</code>
        </p>
      )}
    </div>
  );
}

function Unmatched({ id }: { id: string }) {
  const [cursor, setCursor] = useState<string | undefined>();
  const list = useLoad(async () => unwrap(await api.GET('/admin/libraries/{id}/unmatched', { params: { path: { id }, query: cursor ? { cursor, limit: 25 } : { limit: 25 } } })), [id, cursor]);
  const [pending, setPending] = useState<{ track: Schemas['UnmatchedTrack']; candidate: Schemas['LinkCandidate'] }>();
  const [done, setDone] = useState('');
  const link = useAction(async (track_id: string, replaces_track_id: string) => unwrap(await api.POST('/admin/libraries/{id}/links', { params: { path: { id } }, body: { track_id, replaces_track_id } })));
  if (list.notAvailable) return <NotAvailable what="Unmatched-track linking" />;
  if (list.loading && !list.data) return <Loading />;
  return (
    <>
      <ErrorNote error={list.error ?? link.error} onRetry={list.reload} />
      {done && (
        <p className="notice notice-ok" role="status">
          {done}
        </p>
      )}
      <Table caption={`Unmatched tracks in ${id}`} head={['New track', 'Path', 'Candidates']} empty="No unmatched tracks.">
        {list.data?.tracks.map((t) => (
          <tr key={t.track_id}>
            <td>
              {t.title ? <Name>{t.title}</Name> : '(untitled)'}
              <div className="muted small">
                <Name>{t.artist}</Name> — <Name>{t.album}</Name>
              </div>
            </td>
            <td className="mono small">
              <Name>{t.path}</Name>
            </td>
            <td>
              {t.candidates.length === 0 && <span className="muted">none</span>}
              <ul className="plain">
                {t.candidates.map((c) => (
                  <li key={c.track_id}>
                    <Name>{c.title}</Name> <span className="muted small">({Math.round(c.score * 100)}%)</span>{' '}
                    <button type="button" className="link" onClick={() => setPending({ track: t, candidate: c })} aria-label={`Link ${plain(t.title || 'untitled')} to ${plain(c.title)}`}>
                      Link
                    </button>
                  </li>
                ))}
              </ul>
            </td>
          </tr>
        ))}
      </Table>
      {list.data?.next_cursor && (
        <button type="button" className="secondary" onClick={() => setCursor(list.data?.next_cursor)}>
          Next page
        </button>
      )}
      {pending && (
        <Confirm
          title="Link tracks"
          confirmLabel="Link"
          danger={false}
          busy={link.busy}
          onCancel={() => setPending(undefined)}
          onConfirm={async () => {
            const r = await link.run(pending.track.track_id, pending.candidate.track_id);
            setPending(undefined);
            if (r) {
              setDone(`Linked “${plain(pending.track.title)}” to the old track id; playlists and favourites follow it.`);
              list.reload();
            }
          }}
        >
          <p>
            “<Name>{plain(pending.track.title)}</Name>” becomes a new audio version of the vanished track “<Name>{plain(pending.candidate.title)}</Name>”. Saved positions keep their old media revision.
          </p>
        </Confirm>
      )}
    </>
  );
}

function LibraryCard({ lib, scans }: { lib?: Library; scans: Scan[] }) {
  const id = lib?.id ?? scans[0]!.library_id;
  const [showUnmatched, setShowUnmatched] = useState(false);
  const hasMusic = lib ? lib.media.includes('music') : scans.some((s) => s.media_kind === 'music');
  const needsApproval = scans.some((s) => s.failure_code === 'manifest_requires_removal_approval');
  return (
    <Section title={id} actions={<ScanButton id={id} />}>
      <Table caption={`Roots of ${id}`} head={['Root', 'Kind', 'Generation', 'Accepted', 'Files', 'Errors', 'Status']}>
        {scans.map((s) => (
          <tr key={s.root}>
            <td>{s.root}</td>
            <td>{s.media_kind || 'podcast'}</td>
            <td>{s.last_generation || '—'}</td>
            <td>{s.accepted_at_ns ? dateTime(Math.floor(s.accepted_at_ns / 1e9)) : 'never'}</td>
            <td>{s.files}</td>
            <td>{s.file_errors ? <Badge tone="warn">{s.file_errors}</Badge> : 0}</td>
            <td>{s.failure_code ? <Badge tone="bad">{s.failure_code}</Badge> : <Badge tone="ok">ok</Badge>}</td>
          </tr>
        ))}
      </Table>
      {lib?.pending_removal ? (
        <PendingRemoval
          library={id}
          digest={lib.pending_removal.manifest_digest}
          detail={`Generation ${lib.pending_removal.generation} removes ${lib.pending_removal.removed_tracks} tracks and ${lib.pending_removal.removed_items} items (detected ${lib.pending_removal.detected_at}).`}
        />
      ) : (
        needsApproval && <PendingRemoval library={id} />
      )}
      {lib && lib.scan_history.length > 0 && (
        <details>
          <summary>Scan history ({lib.scan_history.length})</summary>
          <Table caption={`Scan history of ${id}`} head={['Queued', 'Trigger', 'State', 'Generation', 'Files', 'Failure']}>
            {lib.scan_history.map((h) => (
              <tr key={h.id}>
                <td>{h.queued_at}</td>
                <td>{h.trigger}</td>
                <td>{h.state}</td>
                <td>{h.generation ?? '—'}</td>
                <td>{h.files}</td>
                <td>{h.failure_code ?? ''}</td>
              </tr>
            ))}
          </Table>
        </details>
      )}
      {lib && lib.failures.length > 0 && (
        <details>
          <summary>File errors in the latest manifest ({lib.failures.length})</summary>
          <ul className="plain mono small">
            {lib.failures.map((f) => (
              <li key={f.path}>
                <Name>{f.path}</Name>: {f.code}
              </li>
            ))}
          </ul>
        </details>
      )}
      {hasMusic && (
        <div>
          <button type="button" className="secondary" aria-expanded={showUnmatched} onClick={() => setShowUnmatched((v) => !v)}>
            {showUnmatched ? 'Hide' : 'Show'} unmatched tracks{lib ? ` (${lib.unmatched_track_count})` : ''}
          </button>
          {showUnmatched && <Unmatched id={id} />}
        </div>
      )}
    </Section>
  );
}

export function Libraries() {
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')));
  const libs = useLoad(async () => unwrap(await api.GET('/admin/libraries')));
  const groups = new Map<string, Scan[]>();
  for (const s of scans.data?.scans ?? []) groups.set(s.library_id, [...(groups.get(s.library_id) ?? []), s]);
  return (
    <Page title="Libraries">
      {scans.loading && !scans.data && <Loading />}
      <ErrorNote error={scans.error} onRetry={scans.reload} />
      {libs.notAvailable && (
        <p className="muted small" role="status">
          Scan history, per-file failures and removal details are not available on this server; showing the latest scan per root.
        </p>
      )}
      {[...groups.entries()].map(([id, ss]) => (
        <LibraryCard key={id} scans={ss} lib={libs.data?.libraries.find((l) => l.id === id)} />
      ))}
    </Page>
  );
}
