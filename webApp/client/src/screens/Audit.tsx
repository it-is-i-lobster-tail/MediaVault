import { useState, type FormEvent } from 'react';
import { api, unwrap } from '../api/client';
import { Field, Name, NotAvailable, plain, Page, ResourceTable, Section } from '../components/ui';
import { usePaged } from '../hooks';

export function Audit() {
  const [input, setInput] = useState('');
  const [q, setQ] = useState('');
  const list = usePaged(
    async (cursor) => unwrap(await api.GET('/admin/audit', { params: { query: { ...(q ? { q } : {}), ...(cursor ? { cursor } : {}), limit: 50 } } })),
    (p) => p.entries,
    [q],
  );
  const submit = (e: FormEvent) => {
    e.preventDefault();
    setQ(input.trim());
  };
  const n = list.items?.length ?? 0;
  return (
    <Page title="Audit">
      <Section title="Administrative history">
        {list.notAvailable ? (
          <NotAvailable what="The audit log" />
        ) : (
          <>
            <form className="form-row" role="search" onSubmit={submit}>
              <Field label="Search actor, operation or target">{(id) => <input id={id} type="search" value={input} onChange={(e) => setInput(e.target.value)} maxLength={200} />}</Field>
              <button type="submit" className="secondary">
                Search
              </button>
            </form>
            <p className="muted small" role="status">
              {list.items ? `${n}${list.hasMore ? '+' : ''} entr${n === 1 ? 'y' : 'ies'}${q ? ` matching “${plain(q)}”` : ''}` : ''}
            </p>
            <ResourceTable list={list} caption="Audit entries, newest first" head={['When (UTC)', 'Actor', 'Operation', 'Target']} empty={q ? 'No entries match.' : 'No entries yet.'}>
              {(a) => (
                <tr key={a.id}>
                  <td>{a.created_at.replace('T', ' ').replace('Z', '')}</td>
                  <td>
                    <Name>{a.actor}</Name>
                  </td>
                  <td>
                    <Name>{a.operation}</Name>
                  </td>
                  <td className="mono small">
                    <Name>{a.target}</Name>
                  </td>
                </tr>
              )}
            </ResourceTable>
          </>
        )}
      </Section>
    </Page>
  );
}
