import { useState } from 'react';
import { api, ApiError, unwrap, type Schemas } from '../api/client';
import { Confirm, ErrorNote, Field, Loading, Section } from '../components/ui';
import { bytes } from '../format';
import { useAction, useLoad } from '../hooks';

type Policy = Schemas['TranscodePolicy'];
type Rule = Schemas['TranscodeRule'];
type View = Schemas['TranscodeSettingsView'];
type Kind = Exclude<Schemas['ClearTranscodeCache']['kind'], 'all'>;
const kinds: Kind[] = ['music', 'audiobook', 'podcast'];
const labels = { music: 'Music', audiobook: 'Audiobooks', podcast: 'Podcasts', all: 'All media' };
const profiles: Record<Kind, Policy['profiles']> = {
  music: ['flac', '320', '160', '96', '24'],
  audiobook: ['64', '32', '24'],
  podcast: ['64', '32', '24'],
};
const sources: Record<Kind, Rule['source'][]> = {
  music: ['flac', 'mp3', 'aac', 'alac', 'pcm', 'vorbis', 'opus'],
  podcast: ['flac', 'mp3', 'aac'],
  audiobook: ['mp3', 'aac'],
};

function Limit({ label, value, max, change }: { label: string; value: number; max: number; change: (v: number) => void }) {
  return <Field label={label}>{(id) => <input id={id} type="number" min={0} max={max} required value={Number.isNaN(value) ? '' : value} onChange={(e) => change(e.target.valueAsNumber)} />}</Field>;
}

function Rules({ kind, policy, update }: { kind: Kind; policy: Policy; update: (p: Partial<Policy>) => void }) {
  const rules = policy.rules;
  const unused = sources[kind].filter((s) => !rules.some((r) => r.source === s));
  const rates = profiles[kind].filter((p): p is Rule['profile'] => p !== 'flac' && policy.profiles.includes(p));
  const replace = (index: number, rule: Rule) => update({ rules: rules.map((r, i) => (i === index ? rule : r)) });
  const add = () => {
    const profile = rates[0];
    if (!profile || !unused[0]) return;
    update({ rules: [...rules, { source: unused[0], encoder: profile === '24' ? 'opus-mp4' : 'aac', profile }] });
  };
  return (
    <>
      <h3>Available qualities</h3>
      <div className="form-row">
        {profiles[kind].map((p) => {
          const selected = policy.profiles.includes(p);
          return (
            <label key={p}>
              <input
                type="checkbox"
                checked={selected}
                disabled={selected && (policy.profiles.length === 1 || rules.some((r) => r.profile === p))}
                onChange={() => update({ profiles: profiles[kind].filter((v) => (v === p ? !selected : policy.profiles.includes(v))) })}
              />
              {p === 'flac' ? 'FLAC' : p + ' kbps'}
            </label>
          );
        })}
      </div>
      <div className="card-head">
        <h3>Audio conversion rules</h3>
        <button type="button" className="secondary" disabled={!unused.length || !rates.length} onClick={add}>
          Add rule
        </button>
      </div>
      <p className="muted small">Each matching source offers one converted quality for streaming and downloads. Original stays available. Other formats use the server encoder. Rules never upscale lossy audio.</p>
      {rules.map((r, i) => (
        <div className="form-row" key={i} role="group" aria-label={'Rule ' + (i + 1)}>
          <Field label="Source format">
            {(id) => (
              <select id={id} value={r.source} onChange={(e) => replace(i, { ...r, source: e.target.value as Rule['source'] })}>
                {[r.source, ...unused].map((s) => (
                  <option key={s} value={s}>
                    {s.toUpperCase()}
                  </option>
                ))}
              </select>
            )}
          </Field>
          <Field label="Convert to">
            {(id) => (
              <select id={id} value={r.encoder} onChange={(e) => replace(i, { ...r, encoder: e.target.value as Rule['encoder'], profile: e.target.value === 'aac' && r.profile === '24' ? rates[0]! : r.profile })}>
                <option value="aac" disabled={rates.every((v) => v === '24')}>
                  AAC
                </option>
                <option value="opus-mp4">Opus in MP4</option>
              </select>
            )}
          </Field>
          <Field label="Target bitrate">
            {(id) => (
              <select id={id} value={r.profile} onChange={(e) => replace(i, { ...r, profile: e.target.value as Rule['profile'] })}>
                {rates
                  .filter((v) => r.encoder !== 'aac' || v !== '24')
                  .map((v) => (
                    <option key={v} value={v}>
                      {v} kbps
                    </option>
                  ))}
              </select>
            )}
          </Field>
          <button type="button" className="secondary" onClick={() => update({ rules: rules.filter((_, n) => n !== i) })}>
            Remove rule
          </button>
        </div>
      ))}
    </>
  );
}

interface EditorProps {
  view: View;
  kind: Kind;
  select: (kind: Kind) => void;
  report: (message: string) => void;
  reload: () => void;
  refreshStats: () => void;
}

function Editor({ view, kind, select, report, reload, refreshStats }: EditorProps) {
  const [draft, setDraft] = useState(view.settings);
  const [asking, ask] = useState<Kind | 'all'>();
  const save = useAction(async () => unwrap(await api.PUT('/admin/transcodes/settings', { body: { revision: view.revision, settings: draft } })));
  const clear = useAction(async (kind: Kind | 'all') => unwrap(await api.POST('/admin/transcodes/clear', { body: { kind } })));
  const busy = save.busy || clear.busy;
  const dirty = JSON.stringify(draft) !== JSON.stringify(view.settings);
  const policy = draft[kind];
  const ceiling = Math.floor(view.ceiling_bytes / 1048576);
  const change = (settings: View['settings']) => {
    report('');
    setDraft(settings);
  };
  const update = (props: Partial<Policy>) => change({ ...draft, [kind]: { ...policy, ...props } });
  const conflict = save.error instanceof ApiError && save.error.status === 409;
  return (
    <form
      aria-label="Transcoding and cache settings"
      onSubmit={async (e) => {
        e.preventDefault();
        if (!dirty || busy) return;
        if (await save.run()) {
          report('Settings saved.');
          reload();
          refreshStats();
        }
      }}
    >
      <fieldset className="policy-fields" disabled={busy}>
        <div className="form-row">
          <Limit label="Shared cache limit (MiB)" value={draft.shared_mib} max={ceiling} change={(shared_mib) => change({ ...draft, shared_mib })} />
          <p className="muted small">Server maximum {bytes(view.ceiling_bytes)}. Least recently used files are removed first.</p>
        </div>
        <div className="form-row" role="group" aria-label="Media type">
          {kinds.map((k) => (
            <button
              type="button"
              key={k}
              aria-pressed={kind === k}
              className={kind === k ? '' : 'secondary'}
              onClick={(e) => {
                if (e.currentTarget.form?.reportValidity()) select(k);
              }}
            >
              {labels[k]} · {bytes(view.usage[k])}
            </button>
          ))}
        </div>
        <div className="form-grid">
          <Field label="Transcoding">
            {(id) => (
              <select id={id} value={policy.mode} onChange={(e) => update({ mode: e.target.value as Policy['mode'] })}>
                <option value="on_demand">On demand</option>
                <option value="cached">Wait for cached file</option>
                <option value="original">Original only</option>
              </select>
            )}
          </Field>
          <Limit label="Cache limit (MiB)" value={policy.max_mib} max={ceiling} change={(max_mib) => update({ max_mib })} />
          <Limit label="Expire after idle days" value={policy.idle_days} max={3650} change={(idle_days) => update({ idle_days })} />
          <Limit label="Max source file (MiB)" value={policy.source_mib} max={1048576} change={(source_mib) => update({ source_mib })} />
          <Limit label="Max cached file (MiB)" value={policy.file_mib} max={ceiling} change={(file_mib) => update({ file_mib })} />
        </div>
        <p className="muted small">Use 0 for no extra limit or no expiry. Oversized sources play in original quality. Lower limits can evict cached files immediately.</p>
        {policy.mode !== 'original' && <Rules kind={kind} policy={policy} update={update} />}
        <div className="form-row">
          <button type="submit" disabled={!dirty || conflict}>
            Save settings
          </button>
          <button
            type="button"
            className="secondary"
            disabled={!dirty}
            onClick={() => {
              change(view.settings);
              save.clearError();
            }}
          >
            Discard changes
          </button>
        </div>
        {view.usage.legacy > 0 && <p className="muted small">Older files without a media type use {bytes(view.usage.legacy)} of the shared cache.</p>}
        <div className="form-row">
          <button type="button" className="secondary" onClick={() => ask(kind)}>
            Clear cache for {labels[kind]}
          </button>
          <button type="button" className="secondary" onClick={() => ask('all')}>
            Clear all caches
          </button>
        </div>
      </fieldset>
      {conflict ? (
        <p role="alert">
          Another admin changed these settings.{' '}
          <button type="button" onClick={reload}>
            Reload saved settings
          </button>
        </p>
      ) : (
        <ErrorNote error={save.error} />
      )}
      <ErrorNote error={clear.error} />
      {asking && (
        <Confirm
          title={'Clear cache for ' + labels[asking] + '?'}
          confirmLabel="Clear cache"
          busy={clear.busy}
          onCancel={() => ask(undefined)}
          onConfirm={async () => {
            const result = await clear.run(asking);
            ask(undefined);
            if (result) {
              report('Cache entries removed: ' + result.removed);
              reload();
              refreshStats();
            }
          }}
        >
          <p>This server will remove idle converted files. Originals, active streams and files pinned for downloads are kept.</p>
        </Confirm>
      )}
    </form>
  );
}

export function TranscodeSettings({ refreshStats }: { refreshStats: () => void }) {
  const [message, report] = useState('');
  const [kind, select] = useState<Kind>('music');
  const settings = useLoad(async () => unwrap(await api.GET('/admin/transcodes/settings')));
  if (settings.notAvailable || settings.data?.ceiling_bytes === 0) return null;
  return (
    <Section title="Transcoding & cache settings">
      {settings.loading && !settings.data && <Loading />}
      <ErrorNote error={settings.error} onRetry={settings.reload} />
      {settings.data && <Editor kind={kind} select={select} report={report} key={settings.data.revision} view={settings.data} reload={settings.reload} refreshStats={refreshStats} />}
      <div role="status">{message}</div>
    </Section>
  );
}
