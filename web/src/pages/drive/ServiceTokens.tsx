import { useCallback, useEffect, useRef, useState } from 'react';
import { Copy, KeyRound, RefreshCw } from 'lucide-react';
import { Alert } from '../../components/Alert';
import { useConfirm } from '../../components/Dialog';
import { useStepUp } from '../../components/StepUp';
import { When } from '../../components/When';
import { change, record, remove, response } from './client';
import type { Workspace } from './client';

export type ServiceToken = {
  id: string;
  workspace: string;
  name: string;
  role: string;
  expires: number;
  expired: boolean;
};

type Minted = { id: string; token: string; name: string; role: string; expires: number };

const soonWindowSec = 14 * 24 * 60 * 60;

function isServiceToken(v: unknown): v is ServiceToken {
  return record(v) &&
    typeof v.id === 'string' &&
    typeof v.workspace === 'string' &&
    typeof v.name === 'string' &&
    typeof v.role === 'string' &&
    typeof v.expires === 'number' &&
    typeof v.expired === 'boolean';
}

// ServiceTokens lists, creates, renews and revokes workspace-scoped service tokens.
// Every token is capped at 90 days absolute; expired tokens remain visible so managers can see
// why automation stopped and renew them in place (rotating the secret).
export function ServiceTokens({ workspace }: { workspace: Workspace }) {
  const [tokens, setTokens] = useState<ServiceToken[]>([]);
  const [name, setName] = useState('');
  const [role, setRole] = useState<'reader' | 'editor'>('reader');
  const [minted, setMinted] = useState<Minted | null>(null);
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [stepUp, stepUpNode] = useStepUp();
  const [confirm, confirmNode] = useConfirm();
  const loadSeq = useRef(0);

  const load = useCallback(async (signal?: AbortSignal) => {
    const seq = ++loadSeq.current;
    const v = await response(await fetch(`/api/drive/workspaces/${encodeURIComponent(workspace.id)}/tokens`, { signal }));
    if (!Array.isArray(v) || !v.every(isServiceToken)) throw new Error('Invalid service token list');
    if (seq === loadSeq.current) setTokens(v);
  }, [workspace.id]);

  useEffect(() => {
    const ac = new AbortController();
    const seq = loadSeq.current + 1;
    setTokens([]);
    setMinted(null);
    setCopied(false);
    setError('');
    void load(ac.signal).catch(e => {
      if (ac.signal.aborted || seq !== loadSeq.current) return;
      setError(e instanceof Error ? e.message : 'Service tokens unavailable');
    });
    return () => {
      loadSeq.current++;
      ac.abort();
    };
  }, [load]);

  async function run(action: () => Promise<void>) {
    setBusy(true);
    setError('');
    try { await action(); } catch (e) { setError(e instanceof Error ? e.message : 'Operation failed'); } finally { setBusy(false); }
  }

  async function create() {
    const wanted = name.trim();
    if (!wanted) return;
    await run(async () => {
      const out = await stepUp(() => change(`/api/drive/workspaces/${encodeURIComponent(workspace.id)}/tokens`, 'POST', { name: wanted, role }));
      if (!record(out) || typeof out.id !== 'string' || typeof out.token !== 'string' || typeof out.expires !== 'number') throw new Error('Invalid token response');
      setMinted({ id: out.id, token: out.token, name: wanted, role, expires: out.expires });
      setCopied(false);
      setName('');
      await load();
    });
  }

  async function renew(t: ServiceToken) {
    if (!await confirm({
      title: `Renew ${t.name}?`,
      body: 'Renewing revokes the current token at once and creates a new 90-day token shown once. Update any script using the old token.',
      confirm: 'Renew token',
    })) return;
    await run(async () => {
      const out = await stepUp(() => change(`/api/drive/tokens/${encodeURIComponent(t.id)}/renew`, 'POST', {}));
      if (!record(out) || typeof out.id !== 'string' || typeof out.token !== 'string' || typeof out.expires !== 'number') throw new Error('Invalid token response');
      setMinted({ id: out.id, token: out.token, name: typeof out.name === 'string' ? out.name : t.name, role: typeof out.role === 'string' ? out.role : t.role, expires: out.expires });
      setCopied(false);
      await load();
    });
  }

  async function revoke(t: ServiceToken) {
    if (!await confirm({
      title: `Revoke ${t.name}?`,
      body: 'Any script or integration using this token loses access at once.',
      confirm: 'Revoke token',
      danger: true,
    })) return;
    await run(async () => {
      await remove(`/api/drive/tokens/${encodeURIComponent(t.id)}`);
      if (minted?.id === t.id) setMinted(null);
      await load();
    });
  }

  const nowSec = Math.floor(Date.now() / 1000);

  return <section className="panel" aria-labelledby="service-tokens-heading">
    <h2 id="service-tokens-heading">Service tokens</h2>
    <p>Workspace-scoped bearer tokens for automation. Every token expires after 90 days; renew before or after expiry to rotate it.</p>
    <p>A token also ends when a manager revokes it, or when the person who made or last renewed it signs out everywhere or changes or resets their password; then create a new one. It does not work while that person lacks access to this workspace. An ordinary sign-out does not end it.</p>
    {error && <Alert>{error}</Alert>}
    {minted && <div className="panel-section" role="status">
      <Alert tone="info">Copy <strong>{minted.name}</strong> now — this token is shown only once and expires <When value={minted.expires} dateOnly />.</Alert>
      <div className="form-row" style={{ marginTop: '0.5rem' }}>
        <input readOnly aria-label="New service token" value={minted.token} onFocus={e => e.currentTarget.select()} style={{ flex: 1, fontFamily: 'var(--font-mono, monospace)' }} />
        <button type="button" className="btn-secondary" onClick={() => { void navigator.clipboard?.writeText(minted.token).then(() => setCopied(true), () => {}); }}><Copy size={15} aria-hidden="true" />{copied ? 'Copied' : 'Copy'}</button>
        <button type="button" className="btn-ghost" onClick={() => setMinted(null)}>Done</button>
      </div>
    </div>}
    {tokens.length === 0 ? <p className="empty-note">No service tokens yet.</p> : <ul className="item-list" aria-label="Service tokens">{tokens.map(t => {
      const expired = t.expired || t.expires <= nowSec;
      const soon = !expired && t.expires - nowSec <= soonWindowSec;
      return <li key={t.id}>
        <div className="item-main">
          <span className="item-title">
            <KeyRound size={15} aria-hidden="true" />
            {t.name} <span className="badge">{t.role[0].toUpperCase() + t.role.slice(1)}</span>
            {expired && <span className="ky-status" data-ky-status="danger">Expired</span>}
            {soon && <span className="ky-status" data-ky-status="warning">Expires soon</span>}
          </span>
          <span className="item-meta">{expired ? <>Expired <When value={t.expires} /></> : <>Expires <When value={t.expires} /></>}</span>
        </div>
        <div className="item-actions">
          <button type="button" className="btn-secondary btn-sm" disabled={busy} onClick={() => void renew(t)}><RefreshCw size={14} aria-hidden="true" />Renew</button>
          <button type="button" className="btn-danger-quiet btn-sm" disabled={busy} onClick={() => void revoke(t)}>Revoke</button>
        </div>
      </li>;
    })}</ul>}
    <form className="form-row" style={{ marginTop: '1rem' }} onSubmit={e => { e.preventDefault(); void create(); }}>
      <label className="field grow">Token name<input required maxLength={100} value={name} onChange={e => setName(e.target.value)} placeholder="Backup script" /></label>
      <label className="field">Access<select value={role} onChange={e => setRole(e.target.value as 'reader' | 'editor')}><option value="reader">Reader</option><option value="editor">Editor</option></select></label>
      <button className="btn-secondary" disabled={busy || !name.trim()}>Create token</button>
    </form>
    {stepUpNode}
    {confirmNode}
  </section>;
}
