import { useEffect, useState } from 'react';
import { ApiError, api, core, unwrap, video, type Core } from '../api/client';
import { Confirm, ErrorNote, Field, LoadMore, Name, Page, ResourceTable, Section, plain } from '../components/ui';
import { dateTimeMs } from '../format';
import { useAction, useLoad, usePaged } from '../hooks';
import { Link } from '../router';

type Share = Core['Share'];
type Action = Core['ShareAction'];
type Entry = Core['SharedWithMeEntry'];

const corePage = 200;
const at = (cursor: string | undefined) => (cursor ? { cursor } : {});

export const accessLabel: Record<Action, string> = { view: 'View only', download: 'View and download' };
const ends = (ms: number | null) => (ms ? dateTimeMs(ms) : 'Never');

/**
 * A share ends at the close of the chosen day where the owner is, which is
 * what "until 3 March" means to them.
 */
function endOfDay(day: string): number | undefined {
  const [y, m, d] = day.split('-').map(Number);
  if (!y || !m || !d) return undefined;
  return new Date(y, m - 1, d + 1).getTime();
}
function dayOf(ms: number | null): string {
  if (!ms) return '';
  const t = new Date(ms - 1);
  return `${t.getFullYear()}-${String(t.getMonth() + 1).padStart(2, '0')}-${String(t.getDate()).padStart(2, '0')}`;
}
const today = () => dayOf(Date.now() + 1);

/** The error of a dialog, with the server's own explanation when it gave one. */
function DialogError({ error }: { error: Error | undefined }) {
  return (
    <>
      <ErrorNote error={error} />
      {error instanceof ApiError && error.detail && (
        <p className="small">
          <Name>{error.detail}</Name>
        </p>
      )}
    </>
  );
}

function AccessField({ value, onChange }: { value: Action; onChange: (a: Action) => void }) {
  return (
    <fieldset>
      <legend>Access</legend>
      {(['view', 'download'] as const).map((a) => (
        <label key={a} className="check">
          <input type="radio" name="share-access" value={a} checked={value === a} onChange={() => onChange(a)} />
          {accessLabel[a]}
        </label>
      ))}
    </fieldset>
  );
}

function EndsField({ value, onChange }: { value: string; onChange: (day: string) => void }) {
  return (
    <Field label="Ends after (optional)" hint="Leave empty for a share that does not end.">
      {(id, describedBy) => <input id={id} type="date" min={today()} value={value} aria-describedby={describedBy} onChange={(e) => onChange(e.target.value)} />}
    </Field>
  );
}

/** How long typing pauses before the search is sent. */
const searchPause = 250;

/** Users to share with, found by the start of their name. */
function useRecipients() {
  const [q, setQ] = useState('');
  const [term, setTerm] = useState('');
  useEffect(() => {
    const t = setTimeout(() => setTerm(q), searchPause);
    return () => clearTimeout(t);
  }, [q]);
  const list = usePaged(async (cursor) => unwrap(await core.GET('/share-recipients', { params: { query: { ...(term ? { q: term } : {}), ...at(cursor), limit: 50 } } })), (p) => p.items, [term]);
  return { q, setQ, list };
}

function RecipientField({ people, value, onChange }: { people: ReturnType<typeof useRecipients>; value: string; onChange: (id: string) => void }) {
  const { q, setQ, list } = people;
  return (
    <>
      <Field label="Find a user">{(id) => <input id={id} type="search" value={q} maxLength={100} autoComplete="off" onChange={(e) => setQ(e.target.value)} />}</Field>
      <ErrorNote error={list.error} onRetry={list.reload} />
      <Field label="User">
        {(id) => (
          <select id={id} value={value} onChange={(e) => onChange(e.target.value)}>
            <option value="">{list.items?.length === 0 ? 'Nobody matches' : 'Choose…'}</option>
            {list.items?.map((u) => (
              <option key={u.id} value={u.id}>
                {plain(u.display_name)}
              </option>
            ))}
          </select>
        )}
      </Field>
      <LoadMore list={list} />
    </>
  );
}

function NewShare({ resource, what, onDone, onCancel }: { resource: Core['ShareResource']; what: string; onDone: () => void; onCancel: () => void }) {
  const [who, setWho] = useState<'user' | 'everyone'>('user');
  const [chosen, setChosen] = useState('');
  const people = useRecipients();
  // Only a user the list shows can be shared with: a pick a later search
  // hid is dropped, never sent to someone the dialog no longer names.
  const user = people.list.items?.some((u) => u.id === chosen) ? chosen : '';
  if (chosen && !user) setChosen('');
  const [action, setAction] = useState<Action>('view');
  const [day, setDay] = useState('');
  const [missing, setMissing] = useState(false);
  const create = useAction(async (body: Core['ShareCreate']) => unwrap(await core.POST('/shares', { body })));
  const submit = async () => {
    if (who === 'user' && !user) return setMissing(true);
    setMissing(false);
    const expires = day ? endOfDay(day) : undefined;
    const grantee: Core['ShareGrantee'] = who === 'user' ? { kind: 'user', user_id: user } : { kind: 'everyone' };
    if ((await create.run({ resource, grantee, action, ...(expires ? { expires_at: expires } : {}) })) !== undefined) onDone();
  };
  return (
    <Confirm title={`Share ${what}`} confirmLabel="Share" danger={false} busy={create.busy} onConfirm={() => void submit()} onCancel={onCancel}>
      <fieldset>
        <legend>Share with</legend>
        <label className="check">
          <input type="radio" name="share-who" checked={who === 'user'} onChange={() => setWho('user')} />
          One user
        </label>
        <label className="check">
          <input type="radio" name="share-who" checked={who === 'everyone'} onChange={() => setWho('everyone')} />
          Everyone on this server
        </label>
      </fieldset>
      {who === 'user' && <RecipientField people={people} value={user} onChange={setChosen} />}
      {missing && (
        <p className="field-error" role="alert">
          Choose the user to share with.
        </p>
      )}
      <AccessField value={action} onChange={setAction} />
      <EndsField value={day} onChange={setDay} />
      <DialogError error={create.error} />
    </Confirm>
  );
}

function ChangeShare({ share, who, onDone, onConflict, onCancel }: { share: Share; who: string; onDone: () => void; onConflict: () => void; onCancel: () => void }) {
  const [action, setAction] = useState<Action>(share.action);
  const opened = dayOf(share.expires_at);
  const [day, setDay] = useState(opened);
  const change = useAction(async (body: Core['SharePatch']) => {
    try {
      return unwrap(await core.PATCH('/shares/{share_id}', { params: { path: { share_id: share.id } }, body }));
    } catch (e) {
      // The list behind the dialog is out of date too: read it again.
      if (e instanceof ApiError && e.code === 'share_conflict') onConflict();
      throw e;
    }
  });
  const submit = async () => {
    // An untouched day leaves the end exactly as it is (it need not fall at a day's end).
    const ends = day === opened ? {} : { expires_at: (day && endOfDay(day)) || 0 };
    const r = await change.run({ revision: share.revision, action, ...ends });
    if (r !== undefined) onDone();
  };
  return (
    <Confirm title={`Change the share with ${who}`} confirmLabel="Save" danger={false} busy={change.busy} onConfirm={() => void submit()} onCancel={onCancel}>
      <AccessField value={action} onChange={setAction} />
      <EndsField value={day} onChange={setDay} />
      <DialogError error={change.error} />
    </Confirm>
  );
}

function RevokeShare({ share, who, onDone, onCancel }: { share: Share; who: string; onDone: () => void; onCancel: () => void }) {
  const revoke = useAction(async () => unwrap(await core.DELETE('/shares/{share_id}', { params: { path: { share_id: share.id } } })));
  return (
    <Confirm
      title={`Stop sharing with ${who}?`}
      confirmLabel="Revoke"
      busy={revoke.busy}
      onConfirm={() => void revoke.run().then((r) => r !== undefined && onDone())}
      onCancel={onCancel}
    >
      <p>Their next request no longer sees it.</p>
      <DialogError error={revoke.error} />
    </Confirm>
  );
}

type Dialog = { kind: 'new' } | { kind: 'change' | 'revoke'; share: Share };

function Shares({ libraryId, resource, what }: { libraryId: string; resource: Core['ShareResource']; what: string }) {
  const shares = usePaged(
    async (cursor) => unwrap(await core.GET('/shares', { params: { query: { library_id: libraryId, resource_kind: resource.kind, resource_id: resource.id, ...at(cursor), limit: corePage } } })),
    (p) => p.items,
    [libraryId, resource.kind, resource.id],
  );
  // A share names its grantee by id only; the names come from the list an
  // owner picks from, and a user not on its first page goes unnamed.
  const people = useLoad(async () => unwrap(await core.GET('/share-recipients', { params: { query: { limit: corePage } } })));
  const names = new Map(people.data?.items.map((u) => [u.id, u.display_name]));
  const whoOf = (s: Share) => (s.grantee.kind === 'everyone' ? 'everyone' : (names.get(s.grantee.user_id ?? '') ?? 'a user'));
  const [dialog, setDialog] = useState<Dialog>();
  const done = () => {
    setDialog(undefined);
    shares.reload();
  };
  const close = () => setDialog(undefined);
  return (
    <Section
      title="Sharing"
      actions={
        <button type="button" className="secondary" onClick={() => setDialog({ kind: 'new' })}>
          Share…
        </button>
      }
    >
      <ResourceTable list={shares} caption="Shares" head={['With', 'Access', 'Ends', '']} empty="Not shared with anyone.">
        {(s) => {
          const who = whoOf(s);
          return (
            <tr key={s.id}>
              <td>{s.grantee.kind === 'everyone' ? 'Everyone' : <Name>{who}</Name>}</td>
              <td>{accessLabel[s.action]}</td>
              <td>{ends(s.expires_at)}</td>
              <td>
                <span className="inline">
                  <button type="button" className="secondary" aria-label={`Change the share with ${plain(who)}`} onClick={() => setDialog({ kind: 'change', share: s })}>
                    Change
                  </button>
                  <button type="button" className="secondary" aria-label={`Revoke the share with ${plain(who)}`} onClick={() => setDialog({ kind: 'revoke', share: s })}>
                    Revoke
                  </button>
                </span>
              </td>
            </tr>
          );
        }}
      </ResourceTable>
      {dialog?.kind === 'new' && <NewShare resource={resource} what={what} onDone={done} onCancel={close} />}
      {dialog?.kind === 'change' && <ChangeShare share={dialog.share} who={whoOf(dialog.share)} onDone={done} onConflict={shares.reload} onCancel={close} />}
      {dialog?.kind === 'revoke' && <RevokeShare share={dialog.share} who={whoOf(dialog.share)} onDone={done} onCancel={close} />}
    </Section>
  );
}

/** A core library id; the audio products' own library labels are not one. */
const coreId = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/** The caller's core library with this id, read from the list a page at a time. */
async function findLibrary(id: string): Promise<Core['Library'] | null> {
  let cursor: string | undefined;
  const seen = new Set<string>();
  do {
    const p = unwrap(await core.GET('/libraries', { params: { query: { ...at(cursor), limit: corePage } } }));
    const hit = p.items.find((l) => l.id === id);
    if (hit) return hit;
    cursor = p.next_cursor ?? undefined;
    // A cursor answered twice would loop forever.
    if (cursor && seen.has(cursor)) return null;
    if (cursor) seen.add(cursor);
  } while (cursor);
  return null;
}

/**
 * The sharing controls of a library or a title, for its owner only:
 * someone who sees it through a share cannot share it on, and an admin
 * who does not own it does not share it. Only a library core lists can be
 * shared; one known only by an audio label is never sent to core.
 */
export function Sharing({ libraryId, resource, what }: { libraryId: string; resource: Core['ShareResource']; what?: string }) {
  const known = coreId.test(libraryId);
  const lib = useLoad(async () => ({ for: libraryId, library: known ? await findLibrary(libraryId) : null }), [libraryId]);
  if (lib.error && !lib.loading)
    return (
      <div className="notice notice-info" role="status">
        Sharing is unavailable right now.{' '}
        <button type="button" className="link" onClick={lib.reload}>
          Retry
        </button>
      </div>
    );
  // While another library loads, the last answer is for the one before.
  const mine = lib.data && lib.data.for === libraryId ? lib.data.library : null;
  if (mine?.my_role !== 'owner') return null;
  return <Shares libraryId={libraryId} resource={resource} what={what ?? mine.name} />;
}

const videoKinds: Core['LibraryKind'][] = ['movies', 'shows', 'youtube'];

function libraryPath(e: Entry): string {
  const id = encodeURIComponent(e.library.id);
  if (videoKinds.includes(e.library.kind)) return `/video/libraries/${id}`;
  if (e.library.kind === 'podcasts') return '/podcasts';
  return `/${e.library.kind}/libraries/${id}`;
}

function titlePath(e: Entry): string {
  const id = encodeURIComponent(e.resource.id);
  if (videoKinds.includes(e.library.kind)) return `/video/items/${id}`;
  if (e.library.kind === 'music') return `/music/albums/${id}`;
  return `/${e.library.kind}/${id}`;
}

/** A shared title's name, read from its product: the entry carries only its id. */
async function titleName(e: Entry): Promise<string> {
  const id = e.resource.id;
  if (videoKinds.includes(e.library.kind)) return unwrap(await video.GET('/items/{item_id}', { params: { path: { item_id: id } } })).title;
  if (e.library.kind === 'music') return unwrap(await api.GET('/albums/{id}', { params: { path: { id } } })).album.title;
  if (e.library.kind === 'audiobooks') return unwrap(await api.GET('/books/{id}', { params: { path: { id } } })).title;
  return unwrap(await api.GET('/shows/{id}', { params: { path: { id } } })).title;
}

/** One lookup per distinct title, however many entries share it. */
type Names = Map<string, Promise<string>>;

function TitleLink({ e, names }: { e: Entry; names: Names }) {
  const key = `${e.library.kind}/${e.resource.id}`;
  const name = useLoad(() => {
    let p = names.get(key);
    if (!p) {
      p = titleName(e);
      names.set(key, p);
      // A failed lookup is tried again the next time the row is read.
      p.catch(() => names.delete(key));
    }
    return p;
  }, [key]);
  return (
    <Link to={titlePath(e)}>
      <Name>{name.data ?? 'A title'}</Name>
    </Link>
  );
}

export function SharedWithMe() {
  const [names] = useState<Names>(() => new Map());
  const list = usePaged(async (cursor) => unwrap(await core.GET('/me/shared-with-me', { params: { query: { ...at(cursor), limit: corePage } } })), (p) => p.items);
  return (
    <Page title="Shared with me">
      <Section title="Shares">
        <ResourceTable list={list} caption="Shared with me" head={['What', 'Library', 'Shared by', 'Access', 'Ends']} empty="Nobody has shared anything with you yet.">
          {(e) => (
            <tr key={e.share_id}>
              <td>
                {e.resource.kind === 'library' ? (
                  <Link to={libraryPath(e)}>
                    <Name>{e.library.name}</Name>
                  </Link>
                ) : (
                  <TitleLink e={e} names={names} />
                )}
              </td>
              <td>
                {e.resource.kind === 'library' ? 'The whole library' : <Name>{e.library.name}</Name>}
              </td>
              <td>
                <Name>{e.owner.display_name}</Name>
              </td>
              <td>{accessLabel[e.action]}</td>
              <td>{ends(e.expires_at)}</td>
            </tr>
          )}
        </ResourceTable>
      </Section>
    </Page>
  );
}
