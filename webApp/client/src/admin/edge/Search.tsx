import { useState } from 'react';
import { core, unwrap, type Core } from '../../api/client';
import { Badge, Confirm, ErrorNote, Table } from '../../components/ui';
import { count, dateTimeMs, relativeMs } from '../../format';
import { useAction } from '../../hooks';
import { normaliseDraft, SERVICES, type Policy, type Svc } from './policy';

/**
 * Where a service's search lives through the edge; a service that is off
 * there has no search either, and one only passed through searches at the core.
 */
export function searchAt(p: Policy, s: Svc): Core['EdgeSearchAt'] {
  const sp = p.services[s];
  if (!sp || sp.mode === 'off') return 'off';
  return normaliseDraft(sp).search ?? 'core';
}

const stateTone = { building: 'info', ready: 'ok', failed: 'bad' } as const;

/** The index's state, and when the index it serves was built (none while it serves none). */
function State({ ix }: { ix: Core['EdgeIndexStatus'] }) {
  return (
    <>
      <Badge tone={stateTone[ix.state] ?? 'neutral'}>{ix.state}</Badge>{' '}
      {ix.built_at ? <span title={dateTimeMs(ix.built_at)}>{`built ${relativeMs(ix.built_at)}`}</span> : <span className="muted">no index served yet</span>}
    </>
  );
}

function Lag({ lag }: { lag: number }) {
  return lag === 0 ? <>current</> : <Badge tone="warn">{`${count(lag)} behind`}</Badge>;
}

/**
 * The edge's search indexes as it last reported them. The index holds titles in
 * the edge's memory; only counts and sequences come back, never documents or queries.
 */
export function Search({ edge, policy, onChanged }: { edge: Core['Edge']; policy: Policy | undefined; onChanged: () => void }) {
  const [asking, setAsking] = useState<{ act: 'rebuild' | 'drop'; svc: Svc }>();
  const params = (svc: Svc) => ({ params: { path: { edge_id: edge.id, service: svc } } });
  const rebuild = useAction(async (svc: Svc) => {
    unwrap(await core.POST('/admin/edges/{edge_id}/search/{service}/rebuild', params(svc)));
    setAsking(undefined);
    onChanged();
  });
  const drop = useAction(async (svc: Svc) => {
    unwrap(await core.DELETE('/admin/edges/{edge_id}/search/{service}', params(svc)));
    setAsking(undefined);
    onChanged();
  });
  // A refusal for one service must not show in the next dialog, which may be another's.
  const ask = (act: 'rebuild' | 'drop', svc: Svc) => {
    rebuild.clearError();
    drop.clearError();
    setAsking({ act, svc });
  };
  if (!policy) return null;
  const indexes = edge.status?.indexes ?? [];
  return (
    <>
      <h3>Search</h3>
      <Table caption="Search index per service" head={['Service', 'Search', 'Scope', 'State', 'Documents', 'Applied', 'Core', 'Lag', 'Queries (last minute)', '']}>
        {SERVICES.map((svc) => {
          const at = searchAt(policy, svc);
          if (at !== 'edge')
            return (
              <tr key={svc}>
                <th scope="row">{svc}</th>
                <td colSpan={9}>{at === 'core' ? 'at the core: searches pass through to it' : 'off through the edge'}</td>
              </tr>
            );
          const ix = indexes.find((i) => i.index === svc);
          return (
            <tr key={svc}>
              <th scope="row">{svc}</th>
              <td>on the edge</td>
              <td>{policy.services[svc]?.index ?? 'all'}</td>
              {ix ? (
                <>
                  <td>
                    <State ix={ix} />
                  </td>
                  <td>{count(ix.documents)}</td>
                  <td>{count(ix.applied_seq)}</td>
                  <td>{count(ix.applied_seq + ix.lag)}</td>
                  <td>
                    <Lag lag={ix.lag} />
                  </td>
                  <td>{count(ix.queries)}</td>
                </>
              ) : (
                <td colSpan={6} className="muted">
                  not reported yet
                </td>
              )}
              <td>
                <button type="button" className="secondary" aria-label={`Rebuild ${svc} index`} onClick={() => ask('rebuild', svc)}>
                  Rebuild
                </button>{' '}
                <button type="button" className="danger" aria-label={`Drop ${svc} index`} onClick={() => ask('drop', svc)}>
                  Drop
                </button>
              </td>
            </tr>
          );
        })}
      </Table>
      {asking?.act === 'rebuild' && (
        <Confirm title={`Rebuild the ${asking.svc} index?`} confirmLabel="Rebuild" danger={false} busy={rebuild.busy} onConfirm={() => void rebuild.run(asking.svc)} onCancel={() => setAsking(undefined)}>
          <p>The edge pulls a fresh snapshot of the index on its next poll. Searches keep working meanwhile.</p>
          <ErrorNote error={rebuild.error} />
        </Confirm>
      )}
      {asking?.act === 'drop' && (
        <Confirm title={`Drop the ${asking.svc} index?`} confirmLabel="Drop" busy={drop.busy} onConfirm={() => void drop.run(asking.svc)} onCancel={() => setAsking(undefined)}>
          <p>The edge frees the index on its next poll and the service&apos;s search moves to the core: apps search there until search is set back to the edge.</p>
          <ErrorNote error={drop.error} />
        </Confirm>
      )}
    </>
  );
}
