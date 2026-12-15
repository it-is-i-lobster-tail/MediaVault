import { useState, useSyncExternalStore } from 'react';
import { api, getSession, listSessions, revokeSession, subscribeSession, unwrap, type CredentialStatus, type Schemas } from '../api/client';
import { Badge, ErrorNote, Loading, Name, NotAvailable, Page, Section, Stat, Table } from '../components/ui';
import { certTone, count, dateTime, daysLeft, isoToUnix, relative, span, uriLabel, CERT_WARN_DAYS } from '../format';
import { useLoad, useNow } from '../hooks';

type Cert = Omit<Schemas['CertificateSummary'], 'role' | 'sha256'> & { role: string; sha256?: string };

const roleNames: Record<string, string> = {
  server: 'API server',
  server_intermediate: 'Server intermediate',
  server_root: 'Server root',
  listener_root: 'Listener root',
  operator_root: 'Operator root',
  legacy_root: 'Legacy client root',
  issuing: 'Issuing intermediate',
  console_browser: 'Console (browser)',
  console_api: 'Console (API client)',
};

const roleNotes: Record<string, string> = {
  server: 'Presented by the API to every client.',
  server_root: 'Phones pin it when they enroll.',
  listener_root: 'Anchors enrolled listener devices.',
  operator_root: 'Anchors operators and the console.',
  legacy_root: 'Migration only: accepted for either role.',
  issuing: 'Signs enrolled and renewed device certificates; they never outlive it.',
  console_browser: 'Presented by the console to your browser.',
  console_api: 'The console’s identity at the API.',
};

/** Audit operations shown on this page, in words. */
export const eventNames: Record<string, string> = {
  revoke: 'Device revoked',
  enroll: 'Device registered',
  bootstrap: 'Server bootstrapped',
  'enrollment-created': 'Enrollment code issued',
  'enrollment-redeemed': 'Enrollment redeemed',
  'enrollment-locked': 'Enrollment locked after wrong codes',
  'certificate-renewed': 'Certificate renewed',
  'certificate-renewal-refused': 'Renewal refused',
  'certificate-renewal-replayed': 'Renewal replayed',
  'renewal-activated': 'Renewed certificate first used',
  'renewal-pending-replaced': 'Pending renewal replaced',
  'expired-device-replaced': 'Expired device replaced',
  'refused-self-lockout': 'Self-lockout refused',
  'refused-last-operator': 'Last-operator change refused',
};

function eventName(op: string): string {
  if (eventNames[op]) return eventNames[op];
  if (op.startsWith('enrollment-cancelled')) return 'Enrollment cancelled';
  if (op.startsWith('restore-')) return 'Restore: ' + op.slice('restore-'.length).replace(/-/g, ' ');
  if (op.startsWith('account-') && op.includes('disabled')) return 'Account disabled';
  return op;
}

function eventTone(op: string): 'neutral' | 'warn' | 'bad' {
  if (op.startsWith('refused-') || op === 'enrollment-locked' || op === 'certificate-renewal-refused') return 'warn';
  if (op === 'revoke' || op.startsWith('restore-')) return 'bad';
  return 'neutral';
}

function fromCredential(role: string, c: CredentialStatus): Cert | undefined {
  if (!c.not_before || c.key_algorithm === undefined) return undefined;
  return {
    role,
    subject: c.subject ?? '',
    issuer: c.issuer ?? '',
    names: c.names ?? [],
    key_algorithm: c.key_algorithm,
    signature_algorithm: c.signature_algorithm ?? '',
    not_before: isoToUnix(c.not_before),
    not_after: isoToUnix(c.not_after),
  };
}

function Expiry({ unix, now }: { unix: number; now: number }) {
  const tone = certTone(unix, now);
  const d = daysLeft(unix, now);
  return <Badge tone={tone}>{tone === 'bad' ? 'expired' : `${d} day${d === 1 ? '' : 's'} left`}</Badge>;
}

function CertCard({ c, now }: { c: Cert; now: number }) {
  const name = roleNames[c.role] ?? c.role;
  return (
    <li className="cert">
      <h3>
        <span>{name}</span>
        <Expiry unix={c.not_after} now={now} />
      </h3>
      {roleNotes[c.role] && <p className="muted small">{roleNotes[c.role]}</p>}
      <dl className="facts">
        <dt>Subject</dt>
        <dd>{c.subject ? <Name>{c.subject}</Name> : <span className="muted">none (identified by name)</span>}</dd>
        {c.names.length > 0 && (
          <>
            <dt>Names</dt>
            <dd className="mono">
              <Name>{c.names.join(', ')}</Name>
            </dd>
          </>
        )}
        <dt>Issuer</dt>
        <dd>
          <Name>{c.issuer}</Name>
        </dd>
        <dt>Key</dt>
        <dd>{c.key_algorithm}</dd>
        <dt>Signature</dt>
        <dd>{c.signature_algorithm}</dd>
        <dt>Valid from</dt>
        <dd>{dateTime(c.not_before)}</dd>
        <dt>Valid until</dt>
        <dd>
          {dateTime(c.not_after)} ({relative(c.not_after, now)})
        </dd>
        {c.sha256 && (
          <>
            <dt>SHA-256</dt>
            <dd className="mono small">{c.sha256}</dd>
          </>
        )}
      </dl>
    </li>
  );
}

export function Security() {
  const sec = useLoad(async () => unwrap(await api.GET('/admin/security')));
  const session = useSyncExternalStore(subscribeSession, getSession);
  const now = useNow(30000);
  const s = sec.data;
  const certs: Cert[] = [...(s?.certificates ?? [])];
  const creds = session.credentials ?? {};
  for (const [key, role] of [
    ['browser_certificate', 'console_browser'],
    ['api_certificate', 'console_api'],
  ] as const) {
    const c = creds[key];
    const v = c && fromCredential(role, c);
    if (v) certs.push(v);
  }
  const flagged = certs.filter((c) => certTone(c.not_after, now) !== 'ok').sort((a, b) => a.not_after - b.not_after);
  return (
    <Page
      title="Security"
      actions={
        <button type="button" className="secondary" onClick={sec.reload} disabled={sec.loading}>
          Refresh
        </button>
      }
    >
      {session.operator && <Sessions current={session.tag} operator={session.operator} />}
      {sec.notAvailable ? (
        <NotAvailable what="The security overview" />
      ) : (
        <>
          {sec.loading && !s && <Loading />}
          <ErrorNote error={sec.error} onRetry={sec.reload} />
          {flagged.map((c) => (
            <p key={c.role + (c.sha256 ?? '')} className={`notice notice-${certTone(c.not_after, now)}`} role={certTone(c.not_after, now) === 'bad' ? 'alert' : 'status'}>
              {certTone(c.not_after, now) === 'bad'
                ? `The ${roleNames[c.role] ?? c.role} certificate expired ${relative(c.not_after, now)}.`
                : `The ${roleNames[c.role] ?? c.role} certificate expires ${relative(c.not_after, now)} (${dateTime(c.not_after)}).`}{' '}
              {c.role.startsWith('console_') ? (
                <>
                  Renew it with <code>make console-renew</code>.
                </>
              ) : (
                'Plan its rotation (audio/docs/enrollment.md).'
              )}
            </p>
          ))}
          <Section title="Certificates">
            <p className="muted small">Public details only: no keys or private material are ever sent to the console. Certificates within {CERT_WARN_DAYS} days of expiry are flagged.</p>
            {s && (
              <ul className="cert-list" aria-label="Certificates">
                {certs.map((c) => (
                  <CertCard key={c.role + (c.sha256 ?? c.not_after)} c={c} now={now} />
                ))}
              </ul>
            )}
          </Section>
          {s && (
            <>
              <Section title="Device certificates">
                <div className="stats">
                  <Stat label="Active devices" value={count(s.devices.active)} />
                  <Stat label="Listeners" value={count(s.devices.listener)} />
                  <Stat label="Operators" value={count(s.devices.operator)} />
                  <Stat label="Consoles" value={count(s.devices.console)} />
                  <Stat label={`Expiring within ${CERT_WARN_DAYS} d`} value={count(s.devices.expiring_30d)} tone={s.devices.expiring_30d ? 'warn' : undefined} />
                  <Stat label="Expired, still active" value={count(s.devices.expired)} tone={s.devices.expired ? 'bad' : undefined} />
                  <Stat label="Expiry unknown" value={count(s.devices.unknown_expiry)} />
                  <Stat label="Revoked" value={count(s.devices.revoked)} />
                </div>
                <h3>Soonest expiries</h3>
                <Table caption="Active devices whose certificates expire soonest" head={['Device', 'Account', 'Role', 'Expires', 'Left']} empty="No active device has a known expiry.">
                  {s.soonest_expiries.map((d) => (
                    <tr key={d.device_id}>
                      <td className="mono">
                        <Name>{uriLabel(d.uri)}</Name>
                      </td>
                      <td>
                        <Name>{d.account_id}</Name>
                      </td>
                      <td>{d.role}</td>
                      <td>{dateTime(d.not_after)}</td>
                      <td>
                        <Expiry unix={d.not_after} now={now} />
                      </td>
                    </tr>
                  ))}
                </Table>
              </Section>
              <Section title="Pending renewals">
                <p className="muted small">Renewed certificates that are issued but not yet used. The device switches over on its next request with the new key.</p>
                <Table caption="Pending certificate renewals" head={['Device', 'Account', 'Issued', 'New expiry', 'Current expiry']} empty="No renewals are pending.">
                  {s.pending_renewals.map((p) => (
                    <tr key={p.device_id}>
                      <td className="mono">
                        <Name>{uriLabel(p.uri)}</Name>
                      </td>
                      <td>
                        <Name>{p.account_id}</Name>
                      </td>
                      <td>{p.issued_at ? relative(p.issued_at, now) : '—'}</td>
                      <td>{dateTime(p.not_after)}</td>
                      <td>{p.current_not_after ? <Expiry unix={p.current_not_after} now={now} /> : 'unknown'}</td>
                    </tr>
                  ))}
                </Table>
              </Section>
              <Section title="Enrollment listener">
                <p>
                  {s.enrollment.enabled ? <Badge tone="ok">enabled</Badge> : <Badge>not configured</Badge>}{' '}
                  {s.enrollment.issuing_loaded ? <Badge tone="ok">issuing certificate loaded</Badge> : <Badge tone="warn">no issuing certificate</Badge>}
                </p>
                <div className="stats">
                  <Stat label="Open codes" value={count(s.enrollment.open_enrollments)} />
                  <Stat label="Locked enrollments" value={count(s.enrollment.locked_enrollments)} tone={s.enrollment.locked_enrollments ? 'warn' : undefined} />
                  <Stat label="Unknown-code attempts" value={count(s.enrollment.unknown_code_attempts)} />
                </div>
                <div className="grid-2">
                  <dl className="facts">
                    <dt>Code lifetime</dt>
                    <dd>{span(s.enrollment.code_ttl_seconds)}</dd>
                    <dt>Certificate lifetime</dt>
                    <dd>{s.enrollment.leaf_validity_days} days (capped at the issuing certificate)</dd>
                    <dt>Renewal grace</dt>
                    <dd>{s.enrollment.renewal_grace_hours} h</dd>
                    <dt>Wrong codes before lock</dt>
                    <dd>{s.enrollment.max_failures}</dd>
                  </dl>
                  <dl className="facts">
                    <dt>Requests per source</dt>
                    <dd>{s.enrollment.per_ip_per_minute} per minute</dd>
                    <dt>Failures before block</dt>
                    <dd>{s.enrollment.ip_failure_limit} per source in 15 min</dd>
                    <dt>Connections</dt>
                    <dd>
                      {s.enrollment.max_connections} open, {s.enrollment.max_new_connections_per_second} new per second
                    </dd>
                    <dt>Per source</dt>
                    <dd>
                      {s.enrollment.per_source_connections} open, {s.enrollment.per_source_new_connections_per_second} new per second
                    </dd>
                  </dl>
                </div>
              </Section>
              <Section title="Recent security events">
                <p className="muted small">The 50 newest revocations, enrollments, renewals, refusals and restores of the last 90 days. The full history is on the Audit page.</p>
                <Table caption="Recent security events" head={['When', 'Event', 'Actor', 'Target', 'Console session']} empty="No security events in the last 90 days.">
                  {s.events.map((e) => (
                    <tr key={e.id}>
                      <td>{e.created_at.replace('T', ' ').replace('Z', ' UTC')}</td>
                      <td>
                        <Badge tone={eventTone(e.operation)}>{eventName(e.operation)}</Badge>
                        <div className="muted small mono">
                          <Name>{e.operation}</Name>
                        </div>
                      </td>
                      <td>
                        <Name>{e.actor}</Name>
                      </td>
                      <td className="mono">
                        <Name>{e.target}</Name>
                      </td>
                      <td className="mono">{e.console_session || '—'}</td>
                    </tr>
                  ))}
                </Table>
              </Section>
            </>
          )}
        </>
      )}
    </Page>
  );
}


function Sessions({ current, operator }: { current: string; operator: string }) {
  const sessions = useLoad(listSessions);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  async function revoke(tag: string) {
    setBusy(true);
    setError(false);
    try {
      await revokeSession(tag);
      sessions.reload();
    } catch {
      setError(true);
    } finally {
      setBusy(false);
    }
  }
  return (
    <Section title={`Sessions for ${operator}`}>
      <button type="button" className="secondary" onClick={sessions.reload} disabled={sessions.loading || busy}>Refresh sessions</button>
      <ErrorNote error={sessions.error} onRetry={sessions.reload} />
      {error && <p role="alert">Could not revoke this session. Refresh and try again.</p>}
      <ul>
        {sessions.data?.map((s) => (
          <li key={s.tag}>
            <code>{s.tag}</code> · Started {dateTime(isoToUnix(s.created))} · Last used {dateTime(isoToUnix(s.last_used))}{' '}
            {s.tag === current ? ' (this browser)' : (
              <button type="button" className="secondary" disabled={busy || sessions.loading} onClick={() => void revoke(s.tag)} aria-label={`Revoke session ${s.tag}`}>Revoke</button>
            )}
          </li>
        ))}
      </ul>
    </Section>
  );
}
