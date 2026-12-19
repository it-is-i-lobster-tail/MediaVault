import { ApiError, core, unwrap, type Core } from '../../api/client';
import { useLoad } from '../../hooks';

export type Policy = Core['EdgePolicy'];
export type Svc = Core['EdgeService'];
export const SERVICES: Svc[] = ['video', 'music', 'audiobooks', 'podcasts'];

/** Only an edge that serves a service holds anything of it, its search index included; pass and off keep nothing there. */
export const edgeSearchAllowed = (mode: Core['EdgeMode'] | undefined) => mode === 'serve';

/**
 * A service's draft with its search moved to the core where its mode
 * allows none on the edge, so a stored or edited policy never asks for an
 * index the edge would not keep. The same object when nothing moves.
 */
export function normaliseDraft<T extends { mode?: Core['EdgeMode']; search?: Core['EdgeSearchAt'] }>(s: T): T {
  return s.search === 'edge' && !edgeSearchAllowed(s.mode) ? { ...s, search: 'core' } : s;
}

const getPolicy = async (edgeId: string) => unwrap(await core.GET('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edgeId } } }));

/** One edge's policy, loaded once per edge card and shared by the panels that read it. */
export function usePolicy(edgeId: string) {
  return useLoad(() => getPolicy(edgeId), [edgeId]);
}

/**
 * A service as sent: every caller resends services it did not edit, so a
 * stored edge search outside serve goes back at the core, without the index
 * scope the server takes only with edge search.
 */
function toWire<T extends { mode?: Core['EdgeMode']; search?: Core['EdgeSearchAt']; index?: unknown }>(s: T): T {
  const n = normaliseDraft(s);
  if (n === s) return s;
  const out = { ...n };
  delete out.index;
  return out;
}

/**
 * Replaces the whole policy, naming the revision it was edited from. When
 * another admin saved first, the fresh policy comes back instead, for the
 * panel to show what changed and keep its edits for the next save.
 */
export async function putPolicy(edgeId: string, policy: Policy): Promise<{ stored: Policy } | { fresh: Policy }> {
  try {
    const body = { ...policy, services: Object.fromEntries(Object.entries(policy.services).map(([sv, s]) => [sv, s && toWire(s)])) as Policy['services'] };
    return { stored: unwrap(await core.PUT('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edgeId }, header: { 'If-Match': `"${policy.revision}"` } }, body })) };
  } catch (e) {
    if (e instanceof ApiError && e.status === 412) return { fresh: await getPolicy(edgeId) };
    throw e;
  }
}

export type Problems = Record<string, string[]>;

/** The server's 400 (or 422) detail: one "field: message" line per problem. */
export function problemsOf(e: unknown): Problems {
  const out: Problems = {};
  if (!(e instanceof ApiError) || (e.status !== 400 && e.status !== 422)) return out;
  for (const line of e.detail.split('\n')) {
    const at = line.indexOf(': ');
    if (at <= 0) continue;
    (out[line.slice(0, at)] ??= []).push(line.slice(at + 2));
  }
  return out;
}
