import { useEffect, useState, type FormEvent } from 'react';
import { api, fetchQr, unwrap, type QrPath, type Schemas } from '../api/client';
import { Badge, Confirm, CopyButton, ErrorNote, Field, Loading, Page, plain, Section, Table } from '../components/ui';
import { bytes, countdown, dateTime, relative, uriLabel } from '../format';
import { useAction, useLoad, useNow, useSelf } from '../hooks';

type Device = Schemas['AdminDevice'];
type Created = Schemas['EnrollmentCreated'];

const LABEL = /^[a-z0-9][a-z0-9-]{0,62}$/;

/** Draws the console-rendered QR path as SVG elements (no raw markup). */
export function QrCode({ qr, label }: { qr: QrPath; label: string }) {
  return (
    <svg className="qr" viewBox={`0 0 ${qr.size} ${qr.size}`} role="img" aria-label={label} shapeRendering="crispEdges">
      <rect width={qr.size} height={qr.size} className="qr-bg" />
      <path d={qr.path} className="qr-fg" />
    </svg>
  );
}

/** Coarse remaining time for assistive technology ("about 10 minutes"). */
export function remaining(left: number): string {
  if (left <= 30) return 'less than 30 seconds';
  const m = Math.ceil(left / 60);
  if (m <= 1) return '1 minute';
  if (m <= 5) return `${m} minutes`;
  return `${Math.ceil(m / 5) * 5} minutes`;
}

/**
 * The live-region text for the countdown. It changes only at coarse steps
 * (every 5 minutes, then every minute under 5, then at 30 seconds), so a
 * screen reader is not interrupted every second.
 */
export function announcement(left: number): string {
  return left > 0 ? `Enrollment code expires in ${remaining(left)}.` : '';
}

function EnrollmentCode({ created, onDone }: { created: Created; onDone: () => void }) {
  const now = useNow();
  const [qr, setQr] = useState<QrPath>();
  const [qrError, setQrError] = useState<Error>();
  useEffect(() => {
    let live = true;
    fetchQr(created.qr_payload).then(
      (q) => live && setQr(q),
      (e: Error) => live && setQrError(e),
    );
    return () => {
      live = false;
    };
  }, [created.qr_payload]);
  const left = created.expires_at - now;
  const expired = left <= 0;
  return (
    <div className="enroll-code">
      <h3>Enrollment for {uriLabel(created.device_uri)}</h3>
      {expired ? (
        <p className="notice notice-warn" role="alert">
          This code has expired. Start a new enrollment.
        </p>
      ) : (
        <>
          <p>
            Scan this code with the Neptone app on the device. It expires in{' '}
            <strong className="countdown" aria-hidden="true">
              {countdown(left)}
            </strong>
            <span className="visually-hidden">{remaining(left)}</span> and is shown only now.
          </p>
          <p className="visually-hidden" role="status">
            {announcement(left)}
          </p>
          {qr ? <QrCode qr={qr} label={`Enrollment QR code for ${uriLabel(created.device_uri)}`} /> : !qrError && <Loading label="Drawing QR code" />}
          <ErrorNote error={qrError} />
          <div className="field">
            <label htmlFor="qr-payload">Enrollment payload (for devices that cannot scan)</label>
            <textarea id="qr-payload" readOnly rows={3} value={created.qr_payload} className="mono" onFocus={(e) => e.currentTarget.select()} />
          </div>
          <CopyButton text={created.qr_payload} label="Copy payload" />
        </>
      )}
      <dl className="facts small">
        <dt>Account</dt>
        <dd>{created.account_id}</dd>
        <dt>Device URI</dt>
        <dd className="mono">{created.device_uri}</dd>
        <dt>Enroll address</dt>
        <dd className="mono">{created.qr.enroll_address}</dd>
        <dt>Expires</dt>
        <dd>{dateTime(created.expires_at)}</dd>
      </dl>
      <button type="button" className="secondary" onClick={onDone}>
        Done
      </button>
    </div>
  );
}

function StartEnrollment({ accounts, onCreated }: { accounts: Schemas['Account'][]; onCreated: (c: Created) => void }) {
  const initial = new URLSearchParams(window.location.search).get('account') ?? '';
  const eligible = accounts.filter((a) => a.role === 'listener' && !a.disabled);
  const [account, setAccount] = useState(eligible.some((a) => a.id === initial) ? initial : (eligible[0]?.id ?? ''));
  const [label, setLabel] = useState('');
  const act = useAction(async (account_id: string, device_label: string) => unwrap(await api.POST('/admin/enrollments', { body: { account_id, device_label } })));
  const labelOk = LABEL.test(label);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const r = await act.run(account, label);
    if (r) {
      setLabel('');
      onCreated(r);
    }
  };
  if (eligible.length === 0) return <p className="muted">Create an enabled listener account first.</p>;
  return (
    <form className="form-row" onSubmit={submit} aria-label="Start enrollment">
      <Field label="Account">
        {(id) => (
          <select id={id} value={account} onChange={(e) => setAccount(e.target.value)}>
            {eligible.map((a) => (
              <option key={a.id} value={a.id}>
                {plain(a.display_name || a.id)} ({a.id})
              </option>
            ))}
          </select>
        )}
      </Field>
      <Field label="Device label" hint="For example alice-phone. Becomes urn:neptone:device:<label>.">
        {(id, hint) => <input id={id} aria-describedby={hint} value={label} onChange={(e) => setLabel(e.target.value.trim())} aria-invalid={(label !== '' && !labelOk) || undefined} maxLength={63} required />}
      </Field>
      <button type="submit" disabled={act.busy || !labelOk || !account}>
        Start enrollment
      </button>
      <ErrorNote error={act.error} />
    </form>
  );
}

function RevokeButton({ device, onDone }: { device: Device; onDone: () => void }) {
  const [asking, setAsking] = useState(false);
  const act = useAction(async () => unwrap(await api.DELETE('/admin/devices/{id}', { params: { path: { id: device.id } } })));
  const label = uriLabel(device.uri);
  return (
    <>
      <button type="button" className="danger-outline" onClick={() => setAsking(true)} aria-label={`Revoke ${label}`}>
        Revoke
      </button>
      {asking && (
        <Confirm
          title={`Revoke ${label}?`}
          confirmLabel="Revoke device"
          phrase={label}
          busy={act.busy}
          onCancel={() => setAsking(false)}
          onConfirm={async () => {
            const r = await act.run();
            if (r !== undefined) {
              setAsking(false);
              onDone();
            }
          }}
        >
          <p>
            The device <code>{device.uri}</code> stops working immediately and its streams are cut. This cannot be undone; the device needs a new enrollment code to come back.
          </p>
          <ErrorNote error={act.error} />
        </Confirm>
      )}
    </>
  );
}

function CancelEnrollment({ e, onDone }: { e: Schemas['Enrollment']; onDone: () => void }) {
  const act = useAction(async () => unwrap(await api.DELETE('/admin/enrollments/{id}', { params: { path: { id: e.id } } })));
  return (
    <>
      <button type="button" className="secondary" disabled={act.busy} onClick={async () => (await act.run()) !== undefined && onDone()}>
        Cancel code
      </button>
      <ErrorNote error={act.error} />
    </>
  );
}

function expiryBadge(notAfter: number | null, now: number) {
  if (!notAfter) return <span className="muted">unknown</span>;
  const tone = notAfter <= now ? 'bad' : notAfter - now < 14 * 86400 ? 'warn' : 'ok';
  return <Badge tone={tone}>{notAfter <= now ? `expired ${relative(notAfter, now)}` : relative(notAfter, now)}</Badge>;
}

export function Devices() {
  const devices = useLoad(async () => unwrap(await api.GET('/admin/devices')));
  const accounts = useLoad(async () => unwrap(await api.GET('/admin/accounts')));
  const enrollments = useLoad(async () => unwrap(await api.GET('/admin/enrollments')));
  const [created, setCreated] = useState<Created>();
  const [showRevoked, setShowRevoked] = useState(false);
  const now = useNow(30000);
  const self = useSelf();
  const shown = devices.data?.devices.filter((d) => showRevoked || d.active) ?? [];
  return (
    <Page title="Devices">
      <Section title="Enroll a device">
        {created ? (
          <EnrollmentCode
            created={created}
            onDone={() => {
              setCreated(undefined);
              devices.reload();
              enrollments.reload();
            }}
          />
        ) : accounts.data ? (
          <StartEnrollment
            accounts={accounts.data.accounts}
            onCreated={(c) => {
              setCreated(c);
              enrollments.reload();
            }}
          />
        ) : (
          <ErrorNote error={accounts.error} />
        )}
      </Section>
      <Section
        title="Devices"
        actions={
          <span className="inline">
            <label className="check">
              <input type="checkbox" checked={showRevoked} onChange={(e) => setShowRevoked(e.target.checked)} /> Show revoked
            </label>
            <button type="button" className="secondary" onClick={devices.reload}>
              Refresh
            </button>
          </span>
        }
      >
        {devices.loading && !devices.data && <Loading />}
        <ErrorNote error={devices.error} onRetry={devices.reload} />
        <Table caption="Devices" head={['Device', 'Account', 'Source', 'Certificate', 'Last seen', 'Offline copies', 'Status', '']}>
          {shown.map((d) => (
            <tr key={d.id}>
              <td>
                {uriLabel(d.uri)}
                {d.id === self?.device && <Badge tone="info">this console</Badge>}
                <div className="muted small mono">{d.uri}</div>
              </td>
              <td>{d.account_id}</td>
              <td>{d.source}</td>
              <td>
                {expiryBadge(d.not_after, now)}
                {d.renewal_pending && <div className="muted small">renewal pending</div>}
              </td>
              <td>{relative(d.last_seen, now)}</td>
              <td>{d.holdings ? `${d.holdings.downloads} downloads, ${d.holdings.confirmed_files} files (${bytes(d.holdings.confirmed_bytes)})` : '—'}</td>
              <td>{d.active ? <Badge tone="ok">active</Badge> : <Badge>revoked</Badge>}</td>
              <td>{d.active && self && d.id !== self.device && <RevokeButton device={d} onDone={devices.reload} />}</td>
            </tr>
          ))}
        </Table>
      </Section>
      <Section title="Enrollment codes">
        <ErrorNote error={enrollments.error} />
        <Table caption="Enrollment codes" head={['Device', 'Account', 'State', 'Expires', 'Failures', '']}>
          {enrollments.data?.enrollments.slice(0, 50).map((e) => (
            <tr key={e.id}>
              <td>{uriLabel(e.device_uri)}</td>
              <td>{e.account_id}</td>
              <td>
                <Badge tone={e.state === 'redeemed' ? 'ok' : e.state === 'pending' ? 'info' : e.state === 'locked' ? 'bad' : 'neutral'}>{e.state}</Badge>
              </td>
              <td>{dateTime(e.expires_at)}</td>
              <td>{e.failures}</td>
              <td>{(e.state === 'pending' || e.state === 'locked') && <CancelEnrollment e={e} onDone={enrollments.reload} />}</td>
            </tr>
          ))}
        </Table>
      </Section>
    </Page>
  );
}
