import { useCallback, useEffect, useState } from 'react';
import { Alert } from '../components/Alert';
import { useConfirm } from '../components/Dialog';
import { When } from '../components/When';
import { secureFetch } from '../api';
import { bytes, remove, response } from '../pages/drive/client';
import { publicLinks, sharingStatus } from './links';
import type { PublicLink, SharingStatus } from './links';
import { refusal } from './PublicLinkDialog';

const STATUS: Record<string, string> = { uploading: 'Uploading', active: 'Active', expired: 'Expired', exhausted: 'Download limit reached', revoked: 'Revoked' };
const REVOKED: Record<string, string> = { owner: 'by you', takedown: 'after a copyright complaint', strike: 'after a copyright complaint', credentials: 'when your password changed' };
const STEP: Record<number, string> = {
  1: 'A copyright complaint removed one of your public links.',
  2: 'A second copyright complaint in twelve months removed all your public links and suspended new ones for 30 days.',
  3: 'A third copyright complaint in twelve months closed public links for this account.',
};

// PublicLinks (Settings → Files) lists the account's public links with Revoke, and the
// copyright warnings it has not acknowledged. The server keeps no file names, so neither can this.
export function PublicLinks() {
  const [links, setLinks] = useState<PublicLink[] | null>(null);
  const [status, setStatus] = useState<SharingStatus | null>(null);
  const [error, setError] = useState('');
  const [confirm, confirmNode] = useConfirm();

  const load = useCallback(async () => {
    try { const [l, s] = await Promise.all([publicLinks(), sharingStatus()]); setLinks(l); setStatus(s); } catch (e) { setError(e instanceof Error ? e.message : 'Could not load public links'); }
  }, []);
  useEffect(() => { void load(); }, [load]);

  const act = async (work: () => Promise<unknown>) => { setError(''); try { await work(); } catch (e) { setError(e instanceof Error ? e.message : 'That did not work'); } await load(); };
  const revoke = async (l: PublicLink) => {
    if (await confirm({ title: 'Revoke this public link?', body: 'Nobody can download the file through it again. You can make a new link from the file.', confirm: 'Revoke link', danger: true }))
      await act(() => remove(`/api/public-links/${l.id}`));
  };
  const acknowledge = (id: string) => act(async () => response(await secureFetch(`/api/public-links/warnings/${encodeURIComponent(id)}/acknowledge`, { method: 'POST' })));

  const warnings = status?.warnings.filter(w => !w.acknowledged) ?? [];
  return <section aria-labelledby="public-links-heading" className="stack">
    <h2 id="public-links-heading">Public links</h2>
    <p className="hint">Links you made with Public link on an encrypted file. Anyone with a link can download its file until it expires, reaches its limit or you revoke it.</p>
    {warnings.map(w => <div key={w.id} className="alert alert-warn" role="alert">
      <p>{STEP[w.step] ?? STEP[1]} Notice {w.notice}, <When value={w.created_at} dateOnly />. Share only files you have the right to share.</p>
      <div className="button-row"><button type="button" className="btn-secondary btn-sm" onClick={() => void acknowledge(w.id)}>Acknowledge</button></div>
    </div>)}
    {status && !status.allowed && <Alert tone="info">{refusal(status.reason, status.until)}</Alert>}
    {error && <Alert>{error}</Alert>}
    {links && (links.length === 0 ? <p>You have no public links.</p> : <div className="drive-table"><table aria-label="Public links">
      <thead><tr><th>Made</th><th>Expires</th><th className="num">Downloads</th><th className="num">Size</th><th>Status</th><th className="col-actions"><span className="sr-only">Actions</span></th></tr></thead>
      <tbody>{links.map(l => <tr key={l.id}>
        <td><When value={l.created_at} /></td>
        <td><When value={l.expires_at} /></td>
        <td className="num">{l.downloads} of {l.max_downloads}</td>
        <td className="num">{bytes(l.size)}</td>
        <td>{STATUS[l.status] ?? l.status}{l.status === 'revoked' && l.revoke_reason ? ` ${REVOKED[l.revoke_reason] ?? ''}` : ''}</td>
        <td className="col-actions">{(l.status === 'active' || l.status === 'uploading') && <button type="button" className="btn-danger-quiet" onClick={() => void revoke(l)}>Revoke</button>}</td>
      </tr>)}</tbody></table></div>)}
    {confirmNode}
  </section>;
}
