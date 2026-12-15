import { useState, type FormEvent } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { Badge, Confirm, ErrorNote, Field, Loading, Name, Page, Section, Table } from '../components/ui';
import { dateTime, relative, uriLabel } from '../format';
import { useAction, useLoad, useNow, useSelf } from '../hooks';
import { Link } from '../router';

type Account = Schemas['Account'];

const LABEL = /^[a-z0-9][a-z0-9-]{0,62}$/;

function CreateAccount({ onCreated }: { onCreated: (a: Account) => void }) {
  const [name, setName] = useState('');
  const [id, setId] = useState('');
  const act = useAction(async (display_name: string, id: string) => unwrap(await api.POST('/admin/accounts', { body: id ? { display_name, id } : { display_name } })));
  const idOk = id === '' || LABEL.test(id);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const r = await act.run(name.trim(), id);
    if (r) {
      setName('');
      setId('');
      onCreated(r.account);
    }
  };
  return (
    <form className="form-row" onSubmit={submit} aria-label="Create account">
      <Field label="Display name">{(fid) => <input id={fid} value={name} onChange={(e) => setName(e.target.value)} required maxLength={100} />}</Field>
      <Field label="Account id (optional)" hint="Lowercase letters, digits and hyphens. Leave empty for a random id.">
        {(fid, hint) => <input id={fid} aria-describedby={hint} value={id} onChange={(e) => setId(e.target.value)} aria-invalid={!idOk || undefined} maxLength={63} />}
      </Field>
      <button type="submit" disabled={act.busy || !name.trim() || !idOk}>
        Create account
      </button>
      <ErrorNote error={act.error} />
    </form>
  );
}

function ToggleDisabled({ account, onDone }: { account: Account; onDone: () => void }) {
  const [asking, setAsking] = useState(false);
  const act = useAction(async (disabled: boolean) => unwrap(await api.PATCH('/admin/accounts/{id}', { params: { path: { id: account.id } }, body: { disabled } })));
  if (account.disabled) {
    return (
      <>
        <button type="button" className="secondary" disabled={act.busy} onClick={async () => (await act.run(false)) && onDone()}>
          Enable
        </button>
        <ErrorNote error={act.error} />
      </>
    );
  }
  return (
    <>
      <button type="button" className="secondary" onClick={() => setAsking(true)}>
        Disable
      </button>
      <ErrorNote error={act.error} />
      {asking && (
        <Confirm
          title={`Disable ${account.display_name || account.id}?`}
          confirmLabel="Disable account"
          busy={act.busy}
          onCancel={() => setAsking(false)}
          onConfirm={async () => {
            const r = await act.run(true);
            setAsking(false);
            if (r) onDone();
          }}
        >
          <p>All of the account’s devices are refused immediately, its streams end and its pending enrollment codes are cancelled. Devices stay bound, so enabling the account again restores access.</p>
        </Confirm>
      )}
    </>
  );
}

export function Accounts() {
  const list = useLoad(async () => unwrap(await api.GET('/admin/accounts')));
  const self = useSelf()?.account;
  const [created, setCreated] = useState<Account>();
  return (
    <Page title="Accounts">
      <Section title="New listener account">
        <CreateAccount
          onCreated={(a) => {
            setCreated(a);
            list.reload();
          }}
        />
        {created && (
          <p className="notice notice-ok" role="status">
            Created{' '}
            <Link to={`/accounts/${created.id}`}>
              <Name>{created.display_name}</Name>
            </Link>{' '}
            ({created.id}). It has no library access until you grant some on <Link to="/permissions">Permissions</Link>.
          </p>
        )}
      </Section>
      <Section title="All accounts">
        {list.loading && !list.data && <Loading />}
        <ErrorNote error={list.error} onRetry={list.reload} />
        <Table caption="Accounts" head={['Account', 'Role', 'Status', 'Devices', 'Libraries', 'Created', '']}>
          {list.data?.accounts.map((a) => (
            <tr key={a.id}>
              <td>
                <Link to={`/accounts/${a.id}`}>
                  <Name>{a.display_name || a.id}</Name>
                </Link>
                {a.id === self && <Badge tone="info">this console</Badge>}
                <div className="muted small mono">{a.id}</div>
              </td>
              <td>{a.role}</td>
              <td>{a.disabled ? <Badge tone="bad">disabled</Badge> : <Badge tone="ok">enabled</Badge>}</td>
              <td>{a.active_devices}</td>
              <td>{a.libraries.length ? a.libraries.join(', ') : <span className="muted">none</span>}</td>
              <td>{a.created ? dateTime(a.created) : '—'}</td>
              <td>{a.role === 'listener' && a.id !== self && <ToggleDisabled account={a} onDone={list.reload} />}</td>
            </tr>
          ))}
        </Table>
      </Section>
    </Page>
  );
}

export function AccountDetail({ id }: { id: string }) {
  const detail = useLoad(async () => unwrap(await api.GET('/admin/accounts/{id}', { params: { path: { id } } })), [id]);
  const enrollments = useLoad(async () => unwrap(await api.GET('/admin/enrollments', { params: { query: { account_id: id } } })), [id]);
  const now = useNow(30000);
  const self = useSelf();
  const a = detail.data?.account;
  return (
    <Page title={a ? <Name>{a.display_name || a.id}</Name> : 'Account'} actions={<Link to="/accounts">All accounts</Link>}>
      {detail.loading && !detail.data && <Loading />}
      <ErrorNote error={detail.error} onRetry={detail.reload} />
      {a && (
        <>
          <Section title="Account" actions={a.role === 'listener' && a.id !== self?.account ? <ToggleDisabled account={a} onDone={detail.reload} /> : undefined}>
            <dl className="facts">
              <dt>Id</dt>
              <dd className="mono">{a.id}</dd>
              <dt>Role</dt>
              <dd>{a.role}</dd>
              <dt>Status</dt>
              <dd>{a.disabled ? <Badge tone="bad">disabled</Badge> : <Badge tone="ok">enabled</Badge>}</dd>
              <dt>Libraries</dt>
              <dd>
                {a.libraries.length ? a.libraries.join(', ') : 'none'} (<Link to="/permissions">change</Link>)
              </dd>
            </dl>
          </Section>
          <Section title="Devices" actions={a.role === 'listener' && !a.disabled ? <Link to={`/devices?account=${a.id}`}>Enroll a device</Link> : undefined}>
            <Table caption="Devices of this account" head={['Device', 'Source', 'Certificate expires', 'Last seen', 'Status']}>
              {detail.data?.devices.map((d) => (
                <tr key={d.id}>
                  <td>
                    {uriLabel(d.uri)}
                    {d.id === self?.device && <Badge tone="info">this console</Badge>}
                    <div className="muted small mono">{d.uri}</div>
                  </td>
                  <td>{d.source}</td>
                  <td>{relative(d.not_after, now)}</td>
                  <td>{relative(d.last_seen, now)}</td>
                  <td>{d.active ? <Badge tone="ok">active</Badge> : <Badge>revoked</Badge>}</td>
                </tr>
              ))}
            </Table>
          </Section>
          <Section title="Enrollments">
            <ErrorNote error={enrollments.error} />
            <Table caption="Enrollment codes for this account" head={['Device', 'State', 'Created', 'Expires']}>
              {enrollments.data?.enrollments.map((e) => (
                <tr key={e.id}>
                  <td>{uriLabel(e.device_uri)}</td>
                  <td>{e.state}</td>
                  <td>{dateTime(e.created)}</td>
                  <td>{dateTime(e.expires_at)}</td>
                </tr>
              ))}
            </Table>
          </Section>
        </>
      )}
    </Page>
  );
}
