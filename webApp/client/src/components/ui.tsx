import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { ApiError } from '../api/client';
import type { Paged } from '../hooks';

/** Bidirectional embedding and isolate controls (U+202A–202E, U+2066–2069). */
const BIDI_CONTROLS = /[\u202A-\u202E\u2066-\u2069]/g;

/**
 * Text for places that cannot isolate (dialog titles, confirm phrases,
 * accessible names): bidi controls removed, so a name cannot reorder the
 * sentence around it.
 */
export function plain(text: string): string {
  return text.replace(BIDI_CONTROLS, '');
}

/**
 * A user-supplied name (display names, titles, audit fields) rendered in an
 * isolate: right-to-left text or embedded controls cannot reorder the text
 * around it, and long unbroken names wrap.
 */
export function Name({ children, className }: { children: string; className?: string }) {
  return <bdi className={className ? `name ${className}` : 'name'}>{children}</bdi>;
}

export function Page({ title, actions, children }: { title: ReactNode; actions?: ReactNode; children: ReactNode }) {
  return (
    <>
      <header className="page-head">
        <h1 tabIndex={-1}>{title}</h1>
        {actions && <div className="page-actions">{actions}</div>}
      </header>
      {children}
    </>
  );
}

export function Section({ title, actions, children, id }: { title: string; actions?: ReactNode; children: ReactNode; id?: string }) {
  const hid = useId();
  return (
    <section className="card" aria-labelledby={hid} id={id}>
      <div className="card-head">
        <h2 id={hid}>{title}</h2>
        {actions}
      </div>
      {children}
    </section>
  );
}

export function Badge({ tone = 'neutral', children }: { tone?: 'neutral' | 'ok' | 'warn' | 'bad' | 'info'; children: ReactNode }) {
  return <span className={`badge badge-${tone}`}>{children}</span>;
}

export function Loading({ label = 'Loading' }: { label?: string }) {
  return (
    <p className="muted" role="status">
      {label}…
    </p>
  );
}

/** Shown where music, audiobooks and podcasts are switched off. */
export function NotAvailable({ what }: { what: string }) {
  return (
    <div className="notice notice-info" role="status">
      <strong>Not available on this server.</strong> {what} needs music, audiobooks and podcasts, which are off here (no MEDIAVAULT_AUDIO_CONFIG).
    </div>
  );
}

export function ErrorNote({ error, onRetry }: { error: Error | undefined; onRetry?: () => void }) {
  if (!error) return null;
  const api = error instanceof ApiError ? error : undefined;
  return (
    <div className="notice notice-bad" role="alert">
      <strong>{api ? describe(api.code) : 'Something went wrong.'}</strong>
      {api && (
        <span className="muted small">
          {' '}
          ({api.code}
          {api.requestId ? `, request ${api.requestId}` : ''})
        </span>
      )}
      {onRetry && (
        <button type="button" className="link" onClick={onRetry}>
          Retry
        </button>
      )}
    </div>
  );
}

const messages: Record<string, string> = {
  unauthenticated: 'You are not signed in.',
  forbidden: 'This account may not do that.',
  invalid_request: 'The server refused the request as invalid.',
  not_found: 'Not found.',
  conflict: 'That clashes with what is already there.',
  share_exists: 'It is already shared with them. Change that share instead.',
  share_conflict: 'This share changed since you opened it. Close this and try again.',
  reshare_not_allowed: 'You see this through a share, so you cannot share it on.',
  not_owner: 'Only the owner of the library may do this.',
  email_taken: 'Another user already has that email address.',
  email_oidc_linked: 'A user who signs in through the identity provider cannot have a sign-in email.',
  last_admin: 'This would leave the server without an admin.',
  revision_mismatch: 'The policy changed since you loaded it.',
  revision_required: 'The server needs the revision the change applies to. Reload the page and try again.',
  placement_scope_unsupported: 'This version places whole libraries only.',
  edge_limit: 'This server already has an edge. This version runs one edge: delete it before adding another.',
  admin_exists: 'An admin already exists; the setup code is no longer needed.',
  invalid_setup_code: 'That setup code is wrong or has expired.',
  invalid_pairing_code: 'That pairing code is unknown, expired or already decided.',
  paired_session_cannot_approve: 'A device signed in by pairing cannot approve another.',
  paired_session_cannot_register: 'A device signed in by pairing cannot add a passkey.',
  passkeys_disabled: 'Passkeys need a public https address on this server.',
  passkey_failed: 'The passkey was not accepted.',
  scan_in_progress: 'A scan of this library is already running.',
  scan_running: 'A scan of this library is already running.',
  link_conflict: 'Those tracks cannot be linked.',
  settings_changed: 'The settings changed since you loaded them. Reload and try again.',
  rate_limited: 'Too many requests. Wait a moment.',
  request_limit: 'Too many requests. Wait a minute.',
  worker_unavailable: 'The media worker cannot be reached.',
  preparing: 'Search is still getting ready. Try again in a moment.',
  not_owner: 'Only the library’s owner may do that.',
  owner_has_libraries: 'This user owns libraries: give them another owner first.',
  native_disabled: 'Native libraries cannot be created on this server.',
  native_admin_only: 'Only an admin may create a native library.',
  source_mode_not_allowed: 'This kind of library cannot use that storage.',
  native_root_unknown: 'The server has no native root of that name.',
  native_folder_unsuitable: 'That folder is not a directory on a supported local file system.',
  folder_already_bound: 'Another library already reads that folder.',
  folder_overlaps_binding: 'A folder above or below it is already read by another library.',
};

export function describe(code: string): string {
  return messages[code] ?? 'The request failed.';
}

export function Field({ label, hint, children }: { label: string; hint?: string; children: (id: string, describedBy?: string) => ReactNode }) {
  const id = useId();
  const hid = useId();
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      {children(id, hint ? hid : undefined)}
      {hint && (
        <p className="hint" id={hid}>
          {hint}
        </p>
      )}
    </div>
  );
}

/** Copies text with a visible confirmation. */
export function CopyButton({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [state, setState] = useState<'idle' | 'done' | 'failed'>('idle');
  const done = state === 'done';
  return (
    <>
      <button
        type="button"
        className="secondary"
        onClick={() => {
          // Without a clipboard (an insecure origin, a denied permission) the text stays on screen to copy by hand.
          if (!navigator.clipboard) return setState('failed');
          navigator.clipboard.writeText(text).then(
            () => setState('done'),
            () => setState('failed'),
          );
        }}
      >
        {done ? 'Copied' : label}
        <span className="visually-hidden" aria-live="polite">
          {done ? ' to clipboard' : ''}
        </span>
      </button>
      {state === 'failed' && (
        <span className="small" role="status">
          {' '}
          Could not copy: select it and copy it by hand.
        </span>
      )}
    </>
  );
}

/**
 * A modal confirmation. With `phrase`, the confirm button stays disabled
 * until the operator types the phrase exactly (type-to-confirm).
 */
export function Confirm({
  title,
  children,
  confirmLabel,
  phrase,
  danger = true,
  busy = false,
  onConfirm,
  onCancel,
}: {
  title: string;
  children: ReactNode;
  confirmLabel: string;
  phrase?: string;
  danger?: boolean;
  busy?: boolean;
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const [typed, setTyped] = useState('');
  const ref = useRef<HTMLDivElement>(null);
  const tid = useId();
  const iid = useId();
  useEffect(() => {
    const prev = document.activeElement as HTMLElement | null;
    // Everything outside the dialog is inert while it is open: not
    // focusable, not clickable, hidden from assistive technology.
    const host = ref.current?.closest<HTMLElement>('.backdrop');
    const others = Array.from(document.body.children).filter((el): el is HTMLElement => el instanceof HTMLElement && el !== host && !el.inert);
    others.forEach((el) => (el.inert = true));
    ref.current?.querySelector<HTMLElement>('input, button')?.focus();
    return () => {
      others.forEach((el) => (el.inert = false));
      prev?.focus?.();
    };
  }, []);
  // A phrase that is all bidi controls would match an empty field.
  const want = phrase === undefined ? undefined : plain(phrase) || 'delete';
  const ok = want === undefined || typed === want;
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (ok && !busy) onConfirm();
  };
  return createPortal(
    <div className="backdrop">
      <div
        className="dialog"
        role="alertdialog"
        aria-modal="true"
        aria-labelledby={tid}
        ref={ref}
        onKeyDown={(e) => {
          if (e.key === 'Escape') onCancel();
          if (e.key === 'Tab') trapFocus(e, ref.current);
        }}
      >
        <h2 id={tid}>{plain(title)}</h2>
        <form onSubmit={submit}>
          <div className="dialog-body">{children}</div>
          {want !== undefined && (
            <div className="field">
              <label htmlFor={iid}>
                Type <code>{want}</code> to confirm
              </label>
              <input id={iid} value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} />
            </div>
          )}
          <div className="dialog-actions">
            <button type="button" className="secondary" onClick={onCancel}>
              Cancel
            </button>
            <button type="submit" className={danger ? 'danger' : ''} disabled={!ok || busy}>
              {busy ? 'Working…' : confirmLabel}
            </button>
          </div>
        </form>
      </div>
    </div>,
    document.body,
  );
}

function trapFocus(e: React.KeyboardEvent, root: HTMLElement | null) {
  if (!root) return;
  const items = Array.from(root.querySelectorAll<HTMLElement>('input, button, select, textarea, a[href]')).filter((el) => !el.hasAttribute('disabled'));
  if (items.length === 0) return;
  const first = items[0]!;
  const last = items[items.length - 1]!;
  if (e.shiftKey && document.activeElement === first) {
    e.preventDefault();
    last.focus();
  } else if (!e.shiftKey && document.activeElement === last) {
    e.preventDefault();
    first.focus();
  }
}

export function Table({ caption, head, children, empty }: { caption: string; head: ReactNode[]; children: ReactNode; empty?: string }) {
  const rows = Array.isArray(children) ? children.flat().filter(Boolean) : children ? [children] : [];
  return (
    <div className="table-wrap">
      <table>
        <caption className="visually-hidden">{caption}</caption>
        <thead>
          <tr>
            {head.map((h, i) => (
              <th scope="col" key={i}>
                {h === '' ? <span className="visually-hidden">Actions</span> : h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.length === 0 ? (
            <tr>
              <td colSpan={head.length} className="muted">
                {empty ?? 'Nothing yet.'}
              </td>
            </tr>
          ) : (
            children
          )}
        </tbody>
      </table>
    </div>
  );
}

/** The button under a paged list that reads its next page. */
export function LoadMore({ list }: { list: Pick<Paged<unknown>, 'hasMore' | 'loadingMore' | 'loadMore'> }) {
  if (!list.hasMore) return null;
  return (
    <button type="button" className="secondary" disabled={list.loadingMore} onClick={list.loadMore}>
      {list.loadingMore ? 'Loading…' : 'Load more'}
    </button>
  );
}

/**
 * A paged list as a table, in every state: off on this server (with
 * `what`), loading, failed (with a retry), empty, and more to load.
 */
export function ResourceTable<T>({ list, caption, head, empty, what, children }: { list: Paged<T>; caption: string; head: ReactNode[]; empty?: string; what?: string; children: (item: T) => ReactNode }) {
  if (what && list.notAvailable) return <NotAvailable what={what} />;
  return (
    <>
      <ErrorNote error={list.error} onRetry={list.reload} />
      {list.loading && !list.items && <Loading />}
      {list.items && (
        <Table caption={caption} head={head} empty={empty}>
          {list.items.map(children)}
        </Table>
      )}
      <LoadMore list={list} />
    </>
  );
}

export function Stat({ label, value, tone }: { label: string; value: ReactNode; tone?: 'ok' | 'warn' | 'bad' }) {
  return (
    <div className={`stat${tone ? ` stat-${tone}` : ''}`}>
      <div className="stat-value">{value}</div>
      <div className="stat-label">{label}</div>
    </div>
  );
}
