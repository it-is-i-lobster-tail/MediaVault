import { useState, type ReactNode } from 'react';
import { type Core } from '../../api/client';
import { ErrorNote, Loading, Table } from '../../components/ui';
import { useAction, type Load } from '../../hooks';
import { edgeSearchAllowed, normaliseDraft, problemsOf, putPolicy, SERVICES, type Policy, type Problems, type Svc } from './policy';

/**
 * Both kinds of unit are taken at their word: GB and TB are decimal
 * (10^9, 10^12, as disks are sold), GiB and TiB binary (2^30, 2^40).
 */
const UNITS: Record<string, number> = { b: 1, kb: 1e3, mb: 1e6, gb: 1e9, tb: 1e12, kib: 2 ** 10, mib: 2 ** 20, gib: 2 ** 30, tib: 2 ** 40 };
/** Largest first, so a loaded limit reads back in the unit it was most likely typed in. */
const SHOWN = ['TiB', 'TB', 'GiB', 'GB', 'MiB', 'MB'];
export const BYTES_HINT = 'A number with B, MB, GB, TB (powers of 1000) or MiB, GiB, TiB (powers of 1024).';

/** Bytes from "500 GB", "1.5 TiB" or "1024"; undefined when it is not a size. */
export function parseBytes(text: string): number | undefined {
  const m = /^\s*(\d+(?:\.\d+)?)\s*([a-z]*)\s*$/i.exec(text);
  const unit = m ? UNITS[(m[2] || 'b').toLowerCase()] : undefined;
  if (!m || unit === undefined) return undefined;
  const n = Math.round(Number(m[1]) * unit);
  return Number.isSafeInteger(n) ? n : undefined;
}

export function showBytes(n: number): string {
  if (n === 0) return '0';
  const u = SHOWN.find((s) => n % UNITS[s.toLowerCase()]! === 0);
  return u ? `${n / UNITS[u.toLowerCase()]!} ${u}` : `${n} B`;
}

const AUTO = ['TB', 'GB', 'MB'];

/**
 * An approximate size in the unit the form shows `like` in, so a use reads
 * against its limit in the same unit; decimal units when there is no limit
 * to match.
 */
export function sizeLike(n: number, like?: number): string {
  const u = (like ? SHOWN.find((s) => like % UNITS[s.toLowerCase()]! === 0) : undefined) ?? AUTO.find((s) => n >= UNITS[s.toLowerCase()]!);
  return u ? `${Math.round((n / UNITS[u.toLowerCase()]!) * 10) / 10} ${u}` : `${n} B`;
}

interface Row {
  mode: Core['EdgeMode'];
  on_miss: Core['EdgeOnMiss'];
  search: Core['EdgeSearchAt'];
  index: Core['EdgeIndexScope'];
  upload: Core['EdgeUpload'];
  artwork: Core['EdgeArtwork'];
  hot: string;
}
interface Form {
  rows: Record<Svc, Row>;
  web: Core['EdgeWebMode'];
  hot: string;
  cold: string;
}

/** The form's values, with each member's default where the policy leaves it out. */
function toForm(p: Policy): Form {
  const row = (s?: Core['EdgeServicePolicy']): Row => ({
    mode: s?.mode ?? 'off',
    on_miss: s?.on_miss ?? 'fetch',
    search: s?.search ?? 'core',
    index: s?.index ?? 'all',
    upload: s?.upload ?? 'pass',
    artwork: s?.artwork ?? 'placed',
    hot: s?.hot_max_bytes ? showBytes(s.hot_max_bytes) : '',
  });
  return {
    rows: Object.fromEntries(SERVICES.map((sv) => [sv, normaliseDraft(row(p.services[sv]))])) as Record<Svc, Row>,
    web: p.services.web?.mode ?? 'off',
    hot: showBytes(p.hot.max_bytes),
    cold: showBytes(p.cold.max_bytes),
  };
}

/**
 * The whole policy to send: the loaded document with only its services and
 * limits replaced, so placements, the purge counter and the rebuild counters
 * go back as they came. Members that do not apply to a mode are left out,
 * as the server refuses them.
 */
function toPolicy(base: Policy, f: Form): { policy: Policy; problems: Problems } {
  const problems: Problems = {};
  const size = (field: string, text: string, empty: number | undefined) => {
    const n = text.trim() === '' ? empty : parseBytes(text);
    if (n === undefined) problems[field] = [`not a size. ${BYTES_HINT}`];
    return n ?? 0;
  };
  const services: Core['EdgeServices'] = { web: { mode: f.web } };
  for (const sv of SERVICES) {
    const r = f.rows[sv];
    if (r.mode === 'off') {
      services[sv] = { mode: 'off' };
      continue;
    }
    const s: Core['EdgeServicePolicy'] = { mode: r.mode, search: r.search };
    if (r.search === 'edge') s.index = r.index;
    const seq = base.services[sv]?.index_seq;
    if (seq) s.index_seq = seq;
    if (sv !== 'podcasts') s.upload = r.upload;
    if (r.mode === 'serve') {
      s.on_miss = r.on_miss;
      s.artwork = r.artwork;
      const hot = size(`services.${sv}.hot_max_bytes`, r.hot, 0);
      if (hot) s.hot_max_bytes = hot;
    }
    services[sv] = s;
  }
  const hot = { max_bytes: size('hot.max_bytes', f.hot, undefined) };
  const cold = { max_bytes: size('cold.max_bytes', f.cold, undefined) };
  return { policy: { ...base, services, hot, cold }, problems };
}

/** Every member of the document as "path: value", for showing what another admin changed. */
function flat(p: Policy): Record<string, string> {
  const out: Record<string, string> = { purge_seq: String(p.purge_seq), 'hot.max_bytes': showBytes(p.hot.max_bytes), 'cold.max_bytes': showBytes(p.cold.max_bytes) };
  for (const [sv, s] of Object.entries(p.services)) for (const [k, v] of Object.entries(s ?? {})) out[`services.${sv}.${k}`] = k === 'hot_max_bytes' ? showBytes(v as number) : String(v);
  return out;
}

/**
 * What another admin changed, one line each. With `placement`, which names
 * a placement for a person, placements are listed one by one; without it
 * they are only counted.
 */
export function changes(was: Policy, now: Policy, placement?: (p: Core['EdgePlacement']) => string): string[] {
  const a = flat(was);
  const b = flat(now);
  const lines = [...new Set([...Object.keys(a), ...Object.keys(b)])].filter((k) => a[k] !== b[k]).map((k) => `${k}: ${a[k] ?? 'unset'} → ${b[k] ?? 'unset'}`);
  if (JSON.stringify(was.placements) === JSON.stringify(now.placements)) return lines;
  if (!placement) return [...lines, `placements: changed (${now.placements.length} now)`];
  const before = new Map(was.placements.map((p) => [p.id, JSON.stringify(p)]));
  const after = new Set(now.placements.map((p) => p.id));
  for (const p of now.placements) {
    if (!before.has(p.id)) lines.push(`placement added: ${placement(p)}`);
    else if (before.get(p.id) !== JSON.stringify(p)) lines.push(`placement changed: ${placement(p)}`);
  }
  for (const p of was.placements) if (!after.has(p.id)) lines.push(`placement removed: ${placement(p)}`);
  return lines;
}

/** The fields the table shows a control for: a problem anywhere else is listed by name. */
function shownFields(f: Form): Set<string> {
  const out = new Set(['hot.max_bytes', 'cold.max_bytes', 'services.web', 'services.web.mode']);
  for (const sv of SERVICES) {
    const r = f.rows[sv];
    const at = `services.${sv}`;
    out.add(at).add(`${at}.mode`);
    if (r.mode === 'off') continue;
    out.add(`${at}.search`);
    if (r.search === 'edge') out.add(`${at}.index`);
    if (sv !== 'podcasts') out.add(`${at}.upload`);
    if (r.mode === 'serve') out.add(`${at}.on_miss`).add(`${at}.artwork`).add(`${at}.hot_max_bytes`);
  }
  return out;
}

const fieldId = (edgeId: string, field: string) => `p-${edgeId}-${field.replace(/[^a-z0-9]+/gi, '-')}`;

/** What the server or the form found wrong with one control, which points at it with aria-describedby. */
function Problem({ id, list }: { id: string; list?: string[] }) {
  if (!list?.length) return null;
  return (
    <span id={id} className="field-error small">
      {list.join('; ')}
    </span>
  );
}

/** `note` names an element that says why a choice is not offered. */
function Choice<T extends string>({ label, value, options, onChange, id, problems, note }: { label: string; value: T; options: readonly T[]; onChange: (v: T) => void; id: string; problems?: string[]; note?: string }) {
  const bad = !!problems?.length;
  const describedBy = [bad ? id : undefined, note].filter(Boolean).join(' ') || undefined;
  return (
    <>
      <select aria-label={label} value={value} onChange={(e) => onChange(e.target.value as T)} aria-invalid={bad || undefined} aria-describedby={describedBy}>
        {options.map((o) => (
          <option key={o} value={o}>
            {o}
          </option>
        ))}
      </select>
      <Problem id={id} list={problems} />
    </>
  );
}

function Size({ label, value, onChange, id, problems, placeholder }: { label: string; value: string; onChange: (v: string) => void; id: string; problems?: string[]; placeholder?: string }) {
  const bad = !!problems?.length;
  return (
    <>
      <input aria-label={label} value={value} placeholder={placeholder} size={9} onChange={(e) => onChange(e.target.value)} aria-invalid={bad || undefined} aria-describedby={bad ? id : undefined} />
      <Problem id={id} list={problems} />
    </>
  );
}

/** The services table and the edge-wide limits of one edge's policy. */
export function Services({ edgeId, policy: load, onSaved }: { edgeId: string; policy: Load<Policy>; onSaved: () => void }) {
  // The document edits apply to. A conflict replaces it with the fresh one and keeps the form.
  const [base, setBase] = useState<Policy>();
  const [form, setForm] = useState<Form>();
  const [problems, setProblems] = useState<Problems>({});
  const [conflict, setConflict] = useState<string[]>();
  const [saved, setSaved] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [seen, setSeen] = useState<Policy>();
  // Services whose search is at the core because a mode edit moved it there; said in the form until saved, in the row's mode as it stands.
  const [moved, setMoved] = useState<Partial<Record<Svc, true>>>({});
  // A newer policy from elsewhere (a purge) replaces an unedited form; edits stay, and a save then meets the 412 path.
  if (load.data && load.data !== seen) {
    setSeen(load.data);
    if (!base || (!dirty && load.data.revision > base.revision)) {
      setBase(load.data);
      setForm(toForm(load.data));
    }
  }
  const save = useAction(async (was: Policy, policy: Policy) => {
    try {
      const r = await putPolicy(edgeId, policy);
      if ('fresh' in r) {
        setConflict(changes(was, r.fresh));
        setProblems({});
        setBase(r.fresh);
        onSaved();
        return;
      }
      setBase(r.stored);
      setForm(toForm(r.stored));
      setConflict(undefined);
      setProblems({});
      setDirty(false);
      setMoved({});
      setSaved(true);
      onSaved();
    } catch (e) {
      setProblems(problemsOf(e));
      throw e;
    }
  });

  if (!form || !base) return load.error ? <ErrorNote error={load.error} onRetry={load.reload} /> : <Loading label="Loading the policy" />;

  const edit = (next: Partial<Form>) => {
    setForm({ ...form, ...next });
    setDirty(true);
    setSaved(false);
  };
  const editRow = (sv: Svc, next: Partial<Row>) => {
    const want = { ...form.rows[sv], ...next };
    const r = normaliseDraft(want);
    // Back in serve, or a search the admin chose, is no longer the move's doing.
    if (r !== want) setMoved({ ...moved, [sv]: true });
    else if (moved[sv] && (next.search !== undefined || edgeSearchAllowed(r.mode))) {
      const rest = { ...moved };
      delete rest[sv];
      setMoved(rest);
    }
    edit({ rows: { ...form.rows, [sv]: r } });
  };
  const at = (field: string) => problems[field];
  const id = (field: string) => fieldId(edgeId, field);
  const searchNote = id('search-rule');
  const cell = (show: boolean, control: () => ReactNode) => <td>{show ? control() : <span className="muted">—</span>}</td>;
  const shown = shownFields(form);
  const movedNow = SERVICES.filter((sv) => moved[sv] && form.rows[sv].search === 'core' && !edgeSearchAllowed(form.rows[sv].mode));
  const other = Object.entries(problems).filter(([f]) => !shown.has(f));

  const submit = () => {
    setSaved(false);
    const out = toPolicy(base, form);
    setProblems(out.problems);
    if (Object.keys(out.problems).length === 0) void save.run(base, out.policy);
  };

  return (
    <form
      noValidate
      onSubmit={(ev) => {
        ev.preventDefault();
        submit();
      }}
    >
      <h3>Services</h3>
      <p className="muted small">
        Revision {base.revision}. Off: refused through the edge. Pass: through to this server. Serve: the edge serves the objects. <span id={searchNote}>Search &ldquo;edge&rdquo; keeps an index on the edge, so only serve offers it: pass and off keep nothing of a service there.</span>
      </p>
      <Table caption="Services through the edge" head={['Service', 'Mode', 'On miss', 'Search', 'Index', 'Upload', 'Artwork', 'Hot limit']}>
        {SERVICES.map((sv) => {
          const r = form.rows[sv];
          const f = `services.${sv}`;
          const on = r.mode !== 'off';
          const serve = r.mode === 'serve';
          return (
            <tr key={sv}>
              <th scope="row">{sv}</th>
              <td>
                <Choice label={`${sv} mode`} value={r.mode} options={['off', 'pass', 'serve'] as const} onChange={(mode) => editRow(sv, { mode })} id={id(`${f}.mode`)} problems={[...(at(f) ?? []), ...(at(`${f}.mode`) ?? [])]} />
              </td>
              {cell(serve, () => (
                <Choice label={`${sv} on miss`} value={r.on_miss} options={['fetch', 'deny'] as const} onChange={(on_miss) => editRow(sv, { on_miss })} id={id(`${f}.on_miss`)} problems={at(`${f}.on_miss`)} />
              ))}
              {cell(on, () => (
                <Choice
                  label={`${sv} search`}
                  value={r.search}
                  options={edgeSearchAllowed(r.mode) ? (['edge', 'core', 'off'] as const) : (['core', 'off'] as const)}
                  onChange={(search) => editRow(sv, { search })}
                  id={id(`${f}.search`)}
                  problems={at(`${f}.search`)}
                  note={edgeSearchAllowed(r.mode) ? undefined : searchNote}
                />
              ))}
              {cell(on && r.search === 'edge', () => (
                <Choice label={`${sv} index scope`} value={r.index} options={['all', 'placed'] as const} onChange={(index) => editRow(sv, { index })} id={id(`${f}.index`)} problems={at(`${f}.index`)} />
              ))}
              {cell(on && sv !== 'podcasts', () => (
                <Choice label={`${sv} upload`} value={r.upload} options={['pass', 'off'] as const} onChange={(upload) => editRow(sv, { upload })} id={id(`${f}.upload`)} problems={at(`${f}.upload`)} />
              ))}
              {cell(serve, () => (
                <Choice label={`${sv} artwork`} value={r.artwork} options={['all', 'placed', 'on_demand', 'off'] as const} onChange={(artwork) => editRow(sv, { artwork })} id={id(`${f}.artwork`)} problems={at(`${f}.artwork`)} />
              ))}
              {cell(serve, () => (
                <Size label={`${sv} hot limit`} placeholder="edge-wide" value={r.hot} onChange={(hot) => editRow(sv, { hot })} id={id(`${f}.hot_max_bytes`)} problems={at(`${f}.hot_max_bytes`)} />
              ))}
            </tr>
          );
        })}
        <tr>
          <th scope="row">web</th>
          <td>
            <Choice label="web mode" value={form.web} options={['off', 'pass'] as const} onChange={(web) => edit({ web })} id={id('services.web.mode')} problems={[...(at('services.web') ?? []), ...(at('services.web.mode') ?? [])]} />
          </td>
          <td colSpan={6} className="muted small">
            The web pages pass through to this server or are off; nothing else applies.
          </td>
        </tr>
      </Table>
      <div role="status">
        {movedNow.length > 0 && (
          <ul className="notice notice-warn">
            {movedNow.map((sv) => (
              <li key={sv}>
                Search for {sv} moves to core: {form.rows[sv].mode} mode keeps nothing on the edge.
              </li>
            ))}
          </ul>
        )}
      </div>
      <p className="hint">Sizes: {BYTES_HINT} An empty service hot limit leaves only the edge-wide one.</p>
      <div className="form-row">
        <div className="field">
          <label htmlFor={id('hot')}>Hot cache limit</label>
          <input id={id('hot')} value={form.hot} onChange={(e) => edit({ hot: e.target.value })} aria-invalid={!!at('hot.max_bytes') || undefined} aria-describedby={at('hot.max_bytes') ? id('hot.max_bytes') : undefined} />
          <Problem id={id('hot.max_bytes')} list={at('hot.max_bytes')} />
        </div>
        <div className="field">
          <label htmlFor={id('cold')}>Cold store limit</label>
          <input id={id('cold')} value={form.cold} onChange={(e) => edit({ cold: e.target.value })} aria-invalid={!!at('cold.max_bytes') || undefined} aria-describedby={at('cold.max_bytes') ? id('cold.max_bytes') : undefined} />
          <Problem id={id('cold.max_bytes')} list={at('cold.max_bytes')} />
        </div>
      </div>
      {other.length > 0 && (
        <ul className="notice notice-bad">
          {other.map(([f, l]) => (
            <li key={f}>
              {f}: {l.join('; ')}
            </li>
          ))}
        </ul>
      )}
      {conflict && (
        <div className="notice notice-warn" role="alert">
          <strong>The policy changed since you loaded it (now revision {base.revision}).</strong> Your edits are still here; save again to apply them over it.
          {conflict.length > 0 && (
            <ul>
              {conflict.map((l) => (
                <li key={l}>{l}</li>
              ))}
            </ul>
          )}
        </div>
      )}
      <ErrorNote error={save.error} />
      {saved && (
        <p className="muted small" role="status">
          Saved as revision {base.revision}.
        </p>
      )}
      <button type="submit" disabled={save.busy}>
        {save.busy ? 'Saving…' : 'Save services'}
      </button>
    </form>
  );
}
