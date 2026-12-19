import { useId, useState } from 'react';
import { core, unwrap, type Core } from '../../api/client';
import { Badge, Confirm, ErrorNote, LoadMore, Loading, Table } from '../../components/ui';
import { count } from '../../format';
import { useAction, usePaged, type Load, type Paged } from '../../hooks';
import { problemsOf, putPolicy, type Policy, type Problems, type Svc } from './policy';
import { changes } from './Services';

type Placement = Core['EdgePlacement'];
type Library = Core['Library'];
type Libraries = Paged<Library, Core['LibraryPage']>;

/** The policy's maxItems for placements; past it the server refuses the whole document. */
export const PLACEMENT_MAX = 1000;

export const SERVICE_OF: Record<Core['LibraryKind'], Svc> = { movies: 'video', shows: 'video', youtube: 'video', music: 'music', audiobooks: 'audiobooks', podcasts: 'podcasts' };

const libraryPage = async (cursor?: string) => unwrap(await core.GET('/libraries', { params: { query: { all: true, cursor, limit: 200 } } }));

/** A library's name, or why there is none: an id not on the pages read so far may still be on the next. */
function nameOf(libs: Libraries, p: Placement): string {
  if (p.scope !== 'library') return `a single ${p.scope} (this version places whole libraries)`;
  if (!libs.items) return 'library name not loaded';
  const lib = libs.items.find((l) => l.id === p.ref_id);
  if (lib) return lib.name;
  return libs.hasMore ? 'a library not on the pages read yet' : 'unknown library';
}

/** The server names a placement by its index in the list sent; the panel names it by id, which outlives a reorder. */
interface Refusal {
  sent: Placement[];
  problems: Problems;
}

function linesFor(r: Refusal | undefined, id: string): { member: string; text: string }[] {
  if (!r) return [];
  return Object.entries(r.problems).flatMap(([field, list]) => {
    const m = /^placements\[(\d+)\](?:\.(.+))?$/.exec(field);
    return m && r.sent[Number(m[1])]?.id === id ? list.map((text) => ({ member: m[2] ?? '', text })) : [];
  });
}

/** Every problem as a line, a placement named for a person rather than by its index; `skip` leaves out what a field shows already. */
function named(r: Refusal | undefined, label: (p: Placement) => string, skip: (id: string, member: string) => boolean = () => false): string[] {
  if (!r) return [];
  return Object.entries(r.problems).flatMap(([field, list]) => {
    const m = /^placements\[(\d+)\](?:\.(.+))?$/.exec(field);
    const p = m ? r.sent[Number(m[1])] : undefined;
    if (!m || !p) return list.map((l) => `${field}: ${l}`);
    return skip(p.id, m[2] ?? '') ? [] : list.map((l) => `${label(p)}${m[2] ? `, ${m[2]}` : ''}: ${l}`);
  });
}

function ProblemList({ lines }: { lines: string[] }) {
  if (lines.length === 0) return null;
  return (
    <ul className="notice notice-bad">
      {lines.map((l) => (
        <li key={l}>{l}</li>
      ))}
    </ul>
  );
}

function Conflict({ lines, revision }: { lines: string[] | undefined; revision: number }) {
  if (!lines) return null;
  return (
    <div className="notice notice-warn" role="alert">
      <strong>The policy changed since you loaded it (now revision {revision}).</strong> Your change is still here; confirm again to apply it over it.
      {lines.length > 0 && (
        <ul>
          {lines.map((l) => (
            <li key={l}>{l}</li>
          ))}
        </ul>
      )}
    </div>
  );
}

function FieldProblem({ id, list }: { id: string; list: string[] }) {
  if (list.length === 0) return null;
  return (
    <span id={id} className="field-error small">
      {list.join('; ')}
    </span>
  );
}

/** The spec keeps such a placement but the edge holds nothing for it, which an admin would otherwise not see. */
function servedNote(base: Policy, svc: Svc) {
  if (base.services[svc]?.mode === 'serve') return null;
  return (
    <>
      {' '}
      <span className="muted small">holds nothing: {svc} is not served</span>
    </>
  );
}

const SHOWN_AT_FIELD = ['ref_id', 'scope', 'service', 'tier', 'objects'];

interface Draft {
  id: string;
  library: string;
  tier: Core['EdgeTier'];
  objects: Core['EdgePlacementObjects'];
}

function AddDialog({ base, libs, label, refusal, conflict, busy, error, onAdd, onCancel }: { base: Policy; libs: Libraries; label: (p: Placement) => string; refusal: Refusal | undefined; conflict: string[] | undefined; busy: boolean; error: Error | undefined; onAdd: (p: Placement) => void; onCancel: () => void }) {
  // The id is made once, so a retry after a conflict sends the same placement.
  const [d, setD] = useState<Draft>(() => ({ id: crypto.randomUUID(), library: '', tier: 'cold', objects: 'originals' }));
  const [refused, setRefused] = useState<Record<string, string>>({});
  const uid = useId();
  const lib = libs.items?.find((l) => l.id === d.library);
  const svc = lib && SERVICE_OF[lib.kind];
  const server = linesFor(refusal, d.id);
  const at = (members: string[], local?: string) => [...(local ? [local] : []), ...server.filter((l) => members.includes(l.member)).map((l) => l.text)];
  const libraryProblems = at(['ref_id', 'scope', 'service'], refused.library);
  const tierProblems = at(['tier'], refused.tier);
  const objectsProblems = at(['objects']);
  const rest = named(refusal, label, (id, member) => id === d.id && SHOWN_AT_FIELD.includes(member));

  const submit = () => {
    const why: Record<string, string> = {};
    if (!lib || !svc) why.library = 'Choose a library.';
    else if (base.placements.some((p) => p.scope === 'library' && p.ref_id === lib.id && p.tier === d.tier)) why.tier = `${lib.name} is already placed in the ${d.tier} tier.`;
    if (base.placements.length >= PLACEMENT_MAX) why.limit = `The policy holds at most ${PLACEMENT_MAX} placements; remove one first.`;
    setRefused(why);
    if (Object.keys(why).length === 0 && lib && svc) onAdd({ id: d.id, service: svc, scope: 'library', ref_id: lib.id, tier: d.tier, objects: d.objects });
  };
  const select = (name: string, caption: string, value: string, onChange: (v: string) => void, options: [string, string][], problems: string[]) => (
    <div className="field">
      <label htmlFor={`${uid}-${name}`}>{caption}</label>
      <select id={`${uid}-${name}`} value={value} onChange={(e) => onChange(e.target.value)} aria-invalid={problems.length > 0 || undefined} aria-describedby={problems.length > 0 ? `${uid}-${name}-p` : undefined}>
        {options.map(([v, l]) => (
          <option key={v} value={v}>
            {l}
          </option>
        ))}
      </select>
      <FieldProblem id={`${uid}-${name}-p`} list={problems} />
    </div>
  );

  return (
    <Confirm title="Add a placement" confirmLabel="Add" danger={false} busy={busy} onConfirm={submit} onCancel={onCancel}>
      <ErrorNote error={libs.error} onRetry={libs.reload} />
      {libs.loading && !libs.items && <Loading label="Loading the libraries" />}
      {select('library', 'Library', d.library, (library) => setD({ ...d, library }), [['', 'Choose a library'], ...(libs.items ?? []).map((l): [string, string] => [l.id, `${l.name} (${l.kind}, ${SERVICE_OF[l.kind]}, owner ${l.owner.display_name})`])], libraryProblems)}
      <LoadMore list={libs} />
      {lib && svc && (
        <p className="small">
          Service: {svc}.{servedNote(base, svc)}
        </p>
      )}
      {select('tier', 'Tier', d.tier, (tier) => setD({ ...d, tier: tier as Draft['tier'] }), [['cold', 'cold: the edge’s own bucket'], ['hot', 'hot: pinned in the hot cache']], tierProblems)}
      {select('objects', 'Objects', d.objects, (objects) => setD({ ...d, objects: objects as Draft['objects'] }), [['originals', 'originals'], ['all', 'all: originals, kept renditions and subtitles']], objectsProblems)}
      {refused.limit && (
        <p className="notice notice-bad" role="alert">
          {refused.limit}
        </p>
      )}
      <ProblemList lines={rest} />
      <Conflict lines={conflict} revision={base.revision} />
      <ErrorNote error={error} />
    </Confirm>
  );
}

/** The libraries the edge holds ahead of requests, with what the edge last reported holding of each. */
export function Placements({ edge, policy: load, onSaved }: { edge: Core['Edge']; policy: Load<Policy>; onSaved: () => void }) {
  const libs = usePaged(libraryPage, (p) => p.items);
  // A policy this panel stored or met in a conflict, newer than the card's until the card reloads.
  const [own, setOwn] = useState<Policy>();
  const base = own && (!load.data || own.revision >= load.data.revision) ? own : load.data;
  const [asking, setAsking] = useState<{ act: 'add' } | { act: 'remove'; p: Placement }>();
  const [conflict, setConflict] = useState<string[]>();
  const [refusal, setRefusal] = useState<Refusal>();
  const label = (p: Placement) => `${nameOf(libs, p)} (${p.service}, ${p.tier}, ${p.objects})`;

  const save = useAction(async (was: Policy, sent: Placement[]) => {
    setRefusal(undefined);
    try {
      // Only the placements change: services, limits and the counters go back as loaded.
      const r = await putPolicy(edge.id, { ...was, placements: sent });
      if ('fresh' in r) {
        setConflict(changes(was, r.fresh, label));
        setOwn(r.fresh);
        onSaved();
        return;
      }
      setOwn(r.stored);
      setConflict(undefined);
      setAsking(undefined);
      onSaved();
    } catch (e) {
      setRefusal({ sent, problems: problemsOf(e) });
      throw e;
    }
  });

  if (!base) return load.error ? null : <Loading label="Loading the placements" />;

  // A new change starts clean: the last refusal named the list as it was then.
  const ask = (a: NonNullable<typeof asking>) => {
    setRefusal(undefined);
    setAsking(a);
  };
  const close = () => {
    setAsking(undefined);
    setConflict(undefined);
    save.clearError();
  };
  const reported = (p: Placement) => edge.status?.placements.find((s) => s.id === p.id);

  return (
    <>
      <h3>Placements</h3>
      <p className="muted small">Whole libraries the edge keeps ahead of requests: cold in its own bucket, hot pinned in its hot cache. Counts are objects, as the edge last reported them.</p>
      <ErrorNote error={libs.error} onRetry={libs.reload} />
      <Table caption="Placements on the edge" head={['Library', 'Service', 'Tier', 'Objects', 'Desired', 'Held', 'Failed', '']} empty="Nothing placed: the edge fetches on request only.">
        {base.placements.map((p) => {
          const s = reported(p);
          const problems = linesFor(refusal, p.id);
          return (
            <tr key={p.id} className={s && s.failed > 0 ? 'row-failed' : undefined}>
              <th scope="row">
                {nameOf(libs, p)}
                {problems.length > 0 && (
                  <span className="field-error small">
                    {problems.map((l) => (l.member ? `${l.member}: ${l.text}` : l.text)).join('; ')}
                  </span>
                )}
              </th>
              <td>
                {p.service}
                {servedNote(base, p.service)}
              </td>
              <td>{p.tier}</td>
              <td>{p.objects}</td>
              {s ? (
                <>
                  <td>{count(s.desired)}</td>
                  <td>{count(s.held)}</td>
                  <td>
                    {count(s.failed)}
                    {s.failed > 0 && (
                      <>
                        {' '}
                        <Badge tone="bad">failing</Badge>
                      </>
                    )}
                  </td>
                </>
              ) : (
                <td colSpan={3} className="muted">
                  not reported yet
                </td>
              )}
              <td>
                <button type="button" className="danger" aria-label={`Remove ${label(p)}`} onClick={() => ask({ act: 'remove', p })}>
                  Remove
                </button>
              </td>
            </tr>
          );
        })}
      </Table>
      <LoadMore list={libs} />{' '}
      <button type="button" onClick={() => ask({ act: 'add' })}>
        Add placement
      </button>
      {asking?.act === 'add' && <AddDialog base={base} libs={libs} label={label} refusal={refusal} conflict={conflict} busy={save.busy} error={save.error} onAdd={(p) => void save.run(base, [...base.placements, p])} onCancel={close} />}
      {asking?.act === 'remove' && (
        <Confirm title="Remove this placement?" confirmLabel="Remove" busy={save.busy} onConfirm={() => void save.run(base, base.placements.filter((p) => p.id !== asking.p.id))} onCancel={close}>
          <p>
            {label(asking.p)}: the edge stops holding it ahead of requests and frees it on its next poll.
          </p>
          <ProblemList lines={named(refusal, label)} />
          <Conflict lines={conflict} revision={base.revision} />
          <ErrorNote error={save.error} />
        </Confirm>
      )}
    </>
  );
}
