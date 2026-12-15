import { useState, type FormEvent } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { ErrorNote, Field, Loading, Name, NotAvailable, plain, Page, Section, Table } from '../components/ui';
import { useAction, useLoad } from '../hooks';

export function Audit() {
  const [input, setInput] = useState('');
  const [q, setQ] = useState('');
  const [extra, setExtra] = useState<Schemas['AuditEntry'][]>([]);
  const [next, setNext] = useState<string>();
  const first = useLoad(async () => {
    const r = unwrap(await api.GET('/admin/audit', { params: { query: q ? { q, limit: 50 } : { limit: 50 } } }));
    setExtra([]);
    setNext(r.next_cursor || undefined);
    return r;
  }, [q]);
  const more = useAction(async (cursor: string) => unwrap(await api.GET('/admin/audit', { params: { query: q ? { q, cursor, limit: 50 } : { cursor, limit: 50 } } })));
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setQ(input.trim());
  };
  const entries = [...(first.data?.entries ?? []), ...extra];
  return (
    <Page title="Audit">
      <Section title="Administrative history">
        {first.notAvailable ? (
          <NotAvailable what="The audit log" />
        ) : (
          <>
            <form className="form-row" role="search" onSubmit={submit}>
              <Field label="Search actor, operation, target or console session">{(id) => <input id={id} type="search" value={input} onChange={(e) => setInput(e.target.value)} maxLength={200} />}</Field>
              <button type="submit" className="secondary">
                Search
              </button>
            </form>
            {first.loading && !first.data && <Loading />}
            <ErrorNote error={first.error ?? more.error} onRetry={first.reload} />
            <p className="muted small" role="status">
              {first.data ? `${entries.length}${next ? '+' : ''} entr${entries.length === 1 ? 'y' : 'ies'}${q ? ` matching “${plain(q)}”` : ''}` : ''}
            </p>
            <Table caption="Audit entries, newest first" head={['When (UTC)', 'Actor', 'Operation', 'Target']} empty={q ? 'No entries match.' : 'No entries yet.'}>
              {entries.map((a) => (
                <tr key={a.id}>
                  <td>{a.created_at.replace('T', ' ').replace('Z', '')}</td>
                  <td>
                    <Name>{a.actor}</Name>
                    {a.console_session && <div className="muted small mono" title="Console browser session">session {a.console_session}</div>}
                  </td>
                  <td>
                    <Name>{a.operation}</Name>
                  </td>
                  <td className="mono small">
                    <Name>{a.target}</Name>
                  </td>
                </tr>
              ))}
            </Table>
            {next && (
              <button
                type="button"
                className="secondary"
                disabled={more.busy}
                onClick={async () => {
                  const r = await more.run(next);
                  if (r) {
                    setExtra((x) => [...x, ...r.entries]);
                    setNext(r.next_cursor || undefined);
                  }
                }}
              >
                Load more
              </button>
            )}
          </>
        )}
      </Section>
    </Page>
  );
}
