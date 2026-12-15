import { useState } from 'react';
import { api, unwrap, type Schemas } from '../api/client';
import { ErrorNote, Loading, Name, Page, plain, Section } from '../components/ui';
import { useAction, useLoad } from '../hooks';

function Row({ account, libraries, onSaved }: { account: Schemas['Account']; libraries: string[]; onSaved: () => void }) {
  const [sel, setSel] = useState<Set<string>>(() => new Set(account.libraries));
  const [saved, setSaved] = useState(false);
  // Follow the server's grants when they change (after a save or a reload).
  const baseline = account.libraries.join(',');
  const [seen, setSeen] = useState(baseline);
  if (seen !== baseline) {
    setSeen(baseline);
    setSel(new Set(account.libraries));
  }
  const act = useAction(async (libs: string[]) => unwrap(await api.PUT('/admin/accounts/{id}/grants', { params: { path: { id: account.id } }, body: { libraries: libs } })));
  const dirty = sel.size !== account.libraries.length || account.libraries.some((l) => !sel.has(l));
  const name = account.display_name || account.id;
  return (
    <tr>
      <th scope="row">
        <Name>{name}</Name>
        <div className="muted small mono">{account.id}</div>
      </th>
      {libraries.map((l) => (
        <td key={l} className="center-cell">
          <input
            type="checkbox"
            aria-label={`${plain(name)} can use ${l}`}
            checked={sel.has(l)}
            onChange={(e) => {
              const next = new Set(sel);
              if (e.target.checked) next.add(l);
              else next.delete(l);
              setSel(next);
              setSaved(false);
            }}
          />
        </td>
      ))}
      <td>
        <button
          type="button"
          disabled={!dirty || act.busy}
          onClick={async () => {
            const r = await act.run([...sel].sort());
            if (r) {
              setSaved(true);
              onSaved();
            }
          }}
        >
          Save
        </button>
        <span role="status" className="small">
          {saved ? ' Saved' : ''}
        </span>
        <ErrorNote error={act.error} />
      </td>
    </tr>
  );
}

export function Permissions() {
  const accounts = useLoad(async () => unwrap(await api.GET('/admin/accounts')));
  const scans = useLoad(async () => unwrap(await api.GET('/admin/scans')));
  const libraries = [...new Set(scans.data?.scans.map((s) => s.library_id))].sort();
  const listeners = accounts.data?.accounts.filter((a) => a.role === 'listener') ?? [];
  return (
    <Page title="Permissions">
      <Section title="Library access">
        <p className="muted">
          A library is the authorization boundary: an account sees only the libraries ticked here. Saving interrupts the account’s active streams.
        </p>
        {(accounts.loading || scans.loading) && !accounts.data && <Loading />}
        <ErrorNote error={accounts.error ?? scans.error} />
        {accounts.data && scans.data && (
          <div className="table-wrap">
            <table>
              <caption className="visually-hidden">Libraries each listener account can use</caption>
              <thead>
                <tr>
                  <th scope="col">Account</th>
                  {libraries.map((l) => (
                    <th scope="col" key={l} className="center-cell">
                      {l}
                    </th>
                  ))}
                  <th scope="col">
                    <span className="visually-hidden">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                {listeners.length === 0 && (
                  <tr>
                    <td colSpan={libraries.length + 2} className="muted">
                      No listener accounts yet.
                    </td>
                  </tr>
                )}
                {listeners.map((a) => (
                  <Row key={a.id} account={a} libraries={libraries} onSaved={accounts.reload} />
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Section>
    </Page>
  );
}
