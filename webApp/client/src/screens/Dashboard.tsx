import { api, unwrap, type Schemas } from '../api/client';
import { Badge, ErrorNote, Loading, NotAvailable, Page, Section, Stat, Table, Name } from '../components/ui';
import { bytes, dateTime, relative, span } from '../format';
import { useLoad, useNow } from '../hooks';
import { Link } from '../router';

/** Days before expiry at which certificates are flagged. */
export const WARN_DAYS = 30;

function expiryTone(unix: number, now: number): 'ok' | 'warn' | 'bad' {
  if (!unix) return 'warn';
  if (unix <= now) return 'bad';
  return unix - now < WARN_DAYS * 86400 ? 'warn' : 'ok';
}

export function metricsHighlights(m: Schemas['AdminMetrics']) {
  let requests = 0;
  let clientErrors = 0;
  let serverErrors = 0;
  for (const r of Object.values(m.routes)) {
    requests += r.count;
    clientErrors += r.status['4xx'] ?? 0;
    serverErrors += r.status['5xx'] ?? 0;
  }
  return { requests, clientErrors, serverErrors, uptime: m.uptime_seconds };
}

export function Dashboard() {
  const status = useLoad(async () => unwrap(await api.GET('/admin/status')));
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')));
  const accounts = useLoad(async () => unwrap(await api.GET('/admin/accounts')));
  const devices = useLoad(async () => unwrap(await api.GET('/admin/devices')));
  const metrics = useLoad(async () => unwrap(await api.GET('/admin/metrics')));
  const audit = useLoad(async () => unwrap(await api.GET('/admin/audit', { params: { query: { limit: 8 } } })));
  const now = useNow(30000);
  const s = status.data;
  const active = devices.data?.devices.filter((d) => d.active) ?? [];
  const expiring = active.filter((d) => d.not_after && d.not_after - now < 14 * 86400);
  const issuer = s?.issuing_ca_expiry_unix ?? 0;
  const libraries = new Set(scans.data?.scans.map((x) => x.library_id));
  const m = metrics.data ? metricsHighlights(metrics.data) : undefined;
  return (
    <Page title="Dashboard">
      <Section title="Health">
        {status.loading && !s && <Loading />}
        <ErrorNote error={status.error} onRetry={status.reload} />
        {s && (
          <>
            <div className="stats">
              <Stat label="API" value={<Badge tone="ok">reachable</Badge>} />
              <Stat label="Schema" value={s.schema} />
              <Stat label="Active streams" value={s.active_streams} />
              <Stat label="Last backup" value={s.backup_age_seconds === null ? 'never' : `${span(s.backup_age_seconds)} ago`} tone={s.backup_age_seconds === null || s.backup_age_seconds > 2 * 86400 ? 'warn' : undefined} />
              <Stat label="State volume free" value={bytes(s.state_free_bytes)} />
              <Stat label="Backup volume free" value={bytes(s.backup_free_bytes)} />
            </div>
            {issuer === 0 ? (
              <p className="notice notice-warn" role="status">
                No issuing certificate is loaded: enrollment codes and renewals are unavailable.
              </p>
            ) : (
              expiryTone(issuer, now) !== 'ok' && (
                <p className={`notice notice-${expiryTone(issuer, now)}`} role="alert">
                  The issuing certificate expires {relative(issuer, now)} ({dateTime(issuer)}). Device certificates are capped at it: rotate it now.
                </p>
              )
            )}
            {s.certificate_expiry_unix > 0 && expiryTone(s.certificate_expiry_unix, now) !== 'ok' && (
              <p className={`notice notice-${expiryTone(s.certificate_expiry_unix, now)}`} role="alert">
                The API server certificate expires {relative(s.certificate_expiry_unix, now)}.
              </p>
            )}
            <dl className="facts">
              <dt>Issuing certificate</dt>
              <dd>{issuer ? `${dateTime(issuer)} (${relative(issuer, now)})` : 'not loaded'}</dd>
              <dt>Server certificate</dt>
              <dd>{s.certificate_expiry_unix ? `${dateTime(s.certificate_expiry_unix)} (${relative(s.certificate_expiry_unix, now)})` : 'unknown'}</dd>
            </dl>
          </>
        )}
      </Section>
      <div className="grid-2">
        <Section title="Library">
          <ErrorNote error={accounts.error ?? devices.error ?? scans.error} />
          <div className="stats">
            <Stat label="Libraries" value={libraries.size} />
            <Stat label="Files" value={scans.data?.scans.reduce((a, x) => a + x.files, 0) ?? '—'} />
            <Stat label="Accounts" value={accounts.data?.accounts.length ?? '—'} />
            <Stat label="Active devices" value={devices.data ? active.length : '—'} />
            <Stat label="Expiring within 14 d" value={devices.data ? expiring.length : '—'} tone={expiring.length ? 'warn' : undefined} />
          </div>
        </Section>
        <Section title="Metrics">
          <ErrorNote error={metrics.error} />
          {m && (
            <div className="stats">
              <Stat label="Uptime" value={span(m.uptime)} />
              <Stat label="Requests" value={m.requests} />
              <Stat label="4xx" value={m.clientErrors} />
              <Stat label="5xx" value={m.serverErrors} tone={m.serverErrors ? 'bad' : undefined} />
              <Stat label="Denied" value={s?.denied_requests ?? '—'} />
              <Stat label="Progress conflicts" value={s?.progress_conflicts ?? '—'} />
            </div>
          )}
        </Section>
      </div>
      <Section title="Last scans" actions={<Link to="/libraries">Libraries</Link>}>
        <Table caption="Last scan per library root" head={['Library', 'Kind', 'Accepted', 'Files', 'Errors', 'Status']}>
          {scans.data?.scans.map((x) => (
            <tr key={`${x.library_id}-${x.root}`}>
              <td>{x.library_id}</td>
              <td>{x.media_kind || 'podcast'}</td>
              <td>{x.accepted_at_ns ? relative(Math.floor(x.accepted_at_ns / 1e9), now) : 'never'}</td>
              <td>{x.files}</td>
              <td>{x.file_errors}</td>
              <td>{x.failure_code ? <Badge tone="bad">{x.failure_code}</Badge> : <Badge tone="ok">ok</Badge>}</td>
            </tr>
          ))}
        </Table>
      </Section>
      <Section title="Recent activity" actions={<Link to="/audit">Audit log</Link>}>
        {audit.notAvailable ? (
          <NotAvailable what="The audit log" />
        ) : (
          <>
            <ErrorNote error={audit.error} />
            <Table caption="Recent administrative actions" head={['When', 'Actor', 'Operation', 'Target']}>
              {audit.data?.entries.map((a) => (
                <tr key={a.id}>
                  <td>{a.created_at.replace('T', ' ').replace('Z', ' UTC')}</td>
                  <td>
                    <Name>{a.actor}</Name>
                  </td>
                  <td>
                    <Name>{a.operation}</Name>
                  </td>
                  <td className="mono">
                    <Name>{a.target}</Name>
                  </td>
                </tr>
              ))}
            </Table>
          </>
        )}
      </Section>
    </Page>
  );
}
