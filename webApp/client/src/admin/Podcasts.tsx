import { useState, type FormEvent } from 'react';
import { api, unwrap, uuid, type Schemas } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, Loading, Name, NotAvailable, Page, Section, Table } from '../components/ui';
import { bytes, count, relative } from '../format';
import { useAction, useLoad } from '../hooks';

/**
 * A feed can replace an episode's audio (a corrected upload, a new advert
 * cut). The server keeps playing the edition listeners started on until an
 * admin approves another one.
 */
function Editions() {
  const [input, setInput] = useState('');
  const [episode, setEpisode] = useState('');
  const [approving, setApproving] = useState<Schemas['EpisodeEdition']>();
  const list = useLoad(async () => (episode ? unwrap(await api.GET('/admin/episodes/{id}/editions', { params: { path: { id: episode } } })).editions : undefined), [episode]);
  const approve = useAction(async (e: Schemas['EpisodeEdition']) => {
    unwrap(await api.POST('/admin/episodes/{id}/edition', { params: { path: { id: episode }, header: { 'Idempotency-Key': uuid() } }, body: { edition_id: e.edition_id } }));
    setApproving(undefined);
    list.reload();
  });
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setEpisode(input.trim());
  };
  return (
    <Section title="Episode editions">
      <form className="form-row" onSubmit={submit}>
        <Field label="Episode id" hint="From the episode’s page under Podcasts.">
          {(id, d) => <input id={id} aria-describedby={d} className="mono" value={input} onChange={(e) => setInput(e.target.value)} spellCheck={false} />}
        </Field>
        <button type="submit" className="secondary" disabled={input.trim() === ''}>
          Show editions
        </button>
      </form>
      <ErrorNote error={list.error ?? approve.error} />
      {episode && list.loading && <Loading />}
      {list.data && (
        <Table caption="Editions of this episode" head={['Edition', 'Format', 'Length', 'State', '']} empty="This episode has no audio yet.">
          {list.data.map((e) => (
            <tr key={e.edition_id}>
              <td className="mono small">{e.edition_id}</td>
              <td>{e.codec}</td>
              <td className="num">{Math.round(e.duration_ms / 60000)} min</td>
              <td>{e.current ? <Badge tone="ok">playing</Badge> : e.available ? <Badge>kept</Badge> : <Badge tone="warn">file missing</Badge>}</td>
              <td>
                {!e.current && e.available && (
                  <button type="button" className="secondary" onClick={() => setApproving(e)}>
                    Make current
                  </button>
                )}
              </td>
            </tr>
          ))}
        </Table>
      )}
      {approving && (
        <Confirm title="Switch this episode’s audio?" confirmLabel="Make current" danger={false} busy={approve.busy} onConfirm={() => void approve.run(approving)} onCancel={() => setApproving(undefined)}>
          <p>Everyone gets this edition from their next play. Saved positions stay, so they can be off if the two cuts differ in length.</p>
        </Confirm>
      )}
    </Section>
  );
}

export function Podcasts() {
  const sources = useLoad(async () => unwrap(await api.GET('/admin/podcast-sources')).sources);
  const runs = useLoad(async () => unwrap(await api.GET('/admin/podcast-runs')).runs);
  if (sources.notAvailable) {
    return (
      <Page title="Podcasts">
        <NotAvailable what="This page" />
      </Page>
    );
  }
  const reload = () => {
    sources.reload();
    runs.reload();
  };
  return (
    <Page
      title="Podcasts"
      actions={
        <button type="button" className="secondary" onClick={reload} disabled={sources.loading || runs.loading}>
          Refresh
        </button>
      }
    >
      <ErrorNote error={sources.error ?? runs.error} onRetry={reload} />
      {sources.loading && !sources.data && <Loading />}
      {sources.data && (
        <Section title="Collectors">
          <p className="muted small">A collector fetches feeds and audio outside the server and hands over finished batches. Collectors are set up in the server’s configuration file.</p>
          <Table caption="Podcast collectors" head={['Collector', 'Library', 'State', 'Last batch', 'Waiting', 'Blocked', 'Store']} empty="No collector is configured.">
            {sources.data.map((s) => (
              <tr key={s.source_id}>
                <td>
                  <Name>{s.source_id}</Name>
                </td>
                <td>
                  <Name>{s.library_id}</Name>
                </td>
                <td>{s.online ? <Badge tone="ok">online</Badge> : <Badge tone="warn">not seen</Badge>}</td>
                <td>{s.last_success_unix ? relative(s.last_success_unix) : 'never'}</td>
                <td className="num">{count(s.pending_episodes)}</td>
                <td className="num">{s.blocked_episodes > 0 ? <Badge tone="warn">{count(s.blocked_episodes)}</Badge> : 0}</td>
                <td>
                  {bytes(s.library_bytes)} of {bytes(s.library_limit_bytes)}
                </td>
              </tr>
            ))}
          </Table>
        </Section>
      )}
      {runs.data && (
        <Section title="Recent batches">
          <Table caption="Batches the server took from collectors" head={['Collector', 'Batch', 'Generation', 'Taken']} empty="No batch has been taken yet.">
            {runs.data.map((r) => (
              <tr key={`${r.source_id}/${r.batch_id}`}>
                <td>
                  <Name>{r.source_id}</Name>
                </td>
                <td className="mono small">{r.batch_id}</td>
                <td className="num">{r.generation}</td>
                <td>{relative(r.committed_unix)}</td>
              </tr>
            ))}
          </Table>
        </Section>
      )}
      <Editions />
    </Page>
  );
}
