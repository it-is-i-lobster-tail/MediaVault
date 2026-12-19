import { core, unwrap, type Core } from '../../api/client';
import { useLoad } from '../../hooks';

export type Policy = Core['EdgePolicy'];
export type Svc = Core['EdgeService'];
export const SERVICES: Svc[] = ['video', 'music', 'audiobooks', 'podcasts'];

/** One edge's policy, loaded once per edge card and shared by the panels that read it. */
export function usePolicy(edgeId: string) {
  return useLoad(async () => unwrap(await core.GET('/admin/edges/{edge_id}/policy', { params: { path: { edge_id: edgeId } } })), [edgeId]);
}
