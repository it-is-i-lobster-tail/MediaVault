import { Fragment, useEffect, useState } from 'react';
import { core, unwrap, type Core } from '../../api/client';
import { Badge, Confirm, ErrorNote, Table } from '../../components/ui';
import { count, dateTimeMs, relativeMs } from '../../format';
import { useAction } from '../../hooks';
import type { Policy } from './policy';
import { sizeLike } from './Services';

type Usage = Core['EdgeServiceStatus'];

/** How often the card re-reads the edge while a purge waits for the edge's next report. */
export const PURGE_POLL_MS = 5000;
/** Error text comes from the edge, a disposable machine: shown as text and cut to this length. */
export const ERROR_MAX = 200;

export function hitRate(hits: number, misses: number): string {
  const all = hits + misses;
  return all === 0 ? 'no traffic' : `${Math.round((hits / all) * 1000) / 10}%`;
}

export function cut(text: string, max = ERROR_MAX): string {
  return text.length > max ? `${text.slice(0, max - 1)}…` : text;
}

/** A service's limit in a tier: its own hot share where set, else the edge-wide limit. */
function limitOf(p: Policy | undefined, u: Usage): number | undefined {
  if (!p) return undefined;
  if (u.tier === 'cold') return p.cold.max_bytes;
  return p.services[u.service]?.hot_max_bytes || p.hot.max_bytes;
}

function Use({ label, used, limit }: { label: string; used: number; limit: number | undefined }) {
  if (limit === undefined) return <>{sizeLike(used)}</>;
  return (
    <>
      <meter aria-label={label} min={0} max={Math.max(limit, 1)} high={limit * 0.9} value={Math.min(used, limit)} /> {sizeLike(used, limit)} of {limit === 0 ? 'none allowed' : sizeLike(limit, limit)}
      {used > limit && (
        <>
          {' '}
          <Badge tone="warn">over</Badge>
        </>
      )}
    </>
  );
}

/** The edge's cache as it last reported it, the hot cache purge and the edge's last errors. */
/** onRefresh re-reads the edge; onPurged also re-reads the policy, whose revision the purge raised. */
export function Cache({ edge, policy, onRefresh, onPurged }: { edge: Core['Edge']; policy: Policy | undefined; onRefresh: () => void; onPurged: () => void }) {
  const status = edge.status!;
  const [asking, setAsking] = useState(false);
  // The revision the purge made, or a later one: an edge that applied it has purged.
  const [purgedAt, setPurgedAt] = useState<number>();
  const pending = purgedAt !== undefined && (edge.applied_revision ?? -1) < purgedAt;
  const purge = useAction(async () => {
    const before = Math.max(edge.policy_revision, policy?.revision ?? 0);
    unwrap(await core.POST('/admin/edges/{edge_id}/purge', { params: { path: { edge_id: edge.id } } }));
    // The 202 carries no revision, and another admin may have saved since this page read the policy, so read it now.
    // Should that read fail the purge still stands, at least one revision past what was known.
    const at = await core
      .GET('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edge.id } } })
      .then((r) => unwrap(r).revision)
      .catch(() => before + 1);
    setPurgedAt(Math.max(at, before + 1));
    setAsking(false);
    onPurged();
  });
  useEffect(() => {
    if (!pending) return;
    const id = setInterval(onRefresh, PURGE_POLL_MS);
    return () => clearInterval(id);
  }, [pending, onRefresh]);

  const tiers = (['hot', 'cold'] as const).map((tier) => ({ tier, used: status.services.filter((u) => u.tier === tier).reduce((n, u) => n + u.bytes, 0), limit: policy?.[tier].max_bytes }));
  const errors = [...status.errors].sort((a, b) => b.at - a.at);
  return (
    <>
      <h3>Cache</h3>
      <p className="muted small">
        As the edge reported it {relativeMs(status.reported_at)} ({dateTimeMs(status.reported_at)}).
      </p>
      <dl className="facts">
        {tiers.map((t) => (
          <Fragment key={t.tier}>
            <dt>{t.tier === 'hot' ? 'Hot cache' : 'Cold store'}</dt>
            <dd>
              <Use label={`${t.tier} use, all services`} used={t.used} limit={t.limit} />
            </dd>
          </Fragment>
        ))}
      </dl>
      <Table caption="Cache use per service" head={['Service', 'Tier', 'Use', 'Objects', 'Hits', 'Misses', 'Hit rate', 'Evictions']} empty="The edge holds nothing yet.">
        {status.services.map((u) => (
          <tr key={`${u.service}-${u.tier}`}>
            <th scope="row">{u.service}</th>
            <td>{u.tier}</td>
            <td>
              <Use label={`${u.service} ${u.tier} use`} used={u.bytes} limit={limitOf(policy, u)} />
            </td>
            <td>{count(u.objects)}</td>
            <td>{count(u.hits)}</td>
            <td>{count(u.misses)}</td>
            <td>{hitRate(u.hits, u.misses)}</td>
            <td>{count(u.evictions)}</td>
          </tr>
        ))}
      </Table>
      {pending && (
        <p role="status">
          <Badge tone="info">purge pending</Badge> <span className="small">The edge drops its unpinned hot objects on its next poll.</span>
        </p>
      )}
      {purgedAt !== undefined && !pending && (
        <p role="status" className="small">
          The edge applied the purge.
        </p>
      )}
      <button type="button" className="secondary" onClick={() => setAsking(true)}>
        Purge hot cache
      </button>
      {asking && (
        <Confirm title="Purge the hot cache?" confirmLabel="Purge" busy={purge.busy} onConfirm={() => void purge.run()} onCancel={() => setAsking(false)}>
          <p>The edge drops every hot object no hot placement pins, and fetches them again on demand. The cold store is not touched.</p>
          <ErrorNote error={purge.error} />
        </Confirm>
      )}
      <h3>Last errors</h3>
      {errors.length === 0 ? (
        <p className="muted">No errors reported.</p>
      ) : (
        <ul>
          {errors.map((er, i) => (
            <li key={i}>
              {dateTimeMs(er.at)}: <code className="mono">{cut(er.code)}</code>
            </li>
          ))}
        </ul>
      )}
    </>
  );
}
