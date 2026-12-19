import { ApiError, core, unwrap, type Core } from '../../api/client';
import { useLoad } from '../../hooks';

export type Policy = Core['EdgePolicy'];
export type Svc = Core['EdgeService'];
export const SERVICES: Svc[] = ['video', 'music', 'audiobooks', 'podcasts'];

const getPolicy = async (edgeId: string) => unwrap(await core.GET('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edgeId } } }));

/** One edge's policy, loaded once per edge card and shared by the panels that read it. */
export function usePolicy(edgeId: string) {
  return useLoad(() => getPolicy(edgeId), [edgeId]);
}

/**
 * Replaces the whole policy, naming the revision it was edited from. When
 * another admin saved first, the fresh policy comes back instead, for the
 * panel to show what changed and keep its edits for the next save.
 */
export async function putPolicy(edgeId: string, policy: Policy): Promise<{ stored: Policy } | { fresh: Policy }> {
  try {
    return { stored: unwrap(await core.PUT('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edgeId }, header: { 'If-Match': `"${policy.revision}"` } }, body: policy })) };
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
