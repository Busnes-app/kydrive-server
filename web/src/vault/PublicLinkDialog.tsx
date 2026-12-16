import { useEffect, useState } from 'react';
import type { ReactNode } from 'react';
import { Copy } from 'lucide-react';
import { Alert } from '../components/Alert';
import { Dialog } from '../components/Dialog';
import { useStepUp } from '../components/StepUp';
import { When } from '../components/When';
import { HttpError } from '../pages/drive/client';
import { DeviceWiped } from './client';
import { DEFAULT_DAYS, MAX_DAYS, MAX_DOWNLOADS, createLink, linkURL, sharingStatus, uploadLink } from './links';
import type { SharingStatus } from './links';

// refusal says in plain words why this account cannot make public links now.
export function refusal(reason: string | undefined, until?: number): ReactNode {
  const date = until ? <When value={until} dateOnly /> : null;
  switch (reason) {
    case 'payment_required': return 'Public links become available 7 days after your organisation’s first payment. No payment is recorded yet.';
    case 'warm_up': return <>Public links become available 7 days after your organisation’s first payment{date && <>, on {date}</>}.</>;
    case 'suspended': return <>Public links are suspended for this account after a second copyright complaint{date && <> until {date}</>}. Your existing links were removed.</>;
    case 'closed': return 'Public links are closed for this account after repeated copyright complaints.';
    default: return 'Public links are not available for this account.';
  }
}

const whole = (v: number, max: number) => Number.isInteger(v) && v >= 1 && v <= max;

// PublicLinkDialog makes a public link to one file: seal (decrypt the vault copy and encrypt
// it to a fresh link key, in this browser) runs only after the user chooses the limits. A wipe
// while it works goes to onWiped (the drive's wipe handler, which closes this dialog).
export function PublicLinkDialog({ name, seal, onClose, onWiped }: { name: string; seal: () => Promise<{ sealed: Blob; key: string }>; onClose: () => void; onWiped: (e: DeviceWiped) => void }) {
  const [status, setStatus] = useState<SharingStatus | null>(null);
  const [days, setDays] = useState(DEFAULT_DAYS);
  const [downloads, setDownloads] = useState(MAX_DOWNLOADS);
  const [phase, setPhase] = useState<'form' | 'sealing' | 'uploading' | 'done'>('form');
  const [fraction, setFraction] = useState(0);
  const [url, setUrl] = useState('');
  const [error, setError] = useState('');
  const [copied, setCopied] = useState(false);
  const [stepUp, stepUpNode] = useStepUp();

  useEffect(() => {
    let live = true;
    sharingStatus().then(s => { if (live) setStatus(s); }, e => { if (live) setError(e instanceof Error ? e.message : 'Could not check public links'); });
    return () => { live = false; };
  }, []);

  const valid = whole(days, MAX_DAYS) && whole(downloads, MAX_DOWNLOADS);
  const create = async () => {
    setError('');
    try {
      setPhase('sealing');
      const { sealed, key } = await seal();
      setPhase('uploading');
      const link = await uploadLink(sealed, days, downloads, body => stepUp(() => createLink(body)), setFraction);
      setUrl(linkURL(link.id, key));
      setPhase('done');
    } catch (e) {
      if (e instanceof DeviceWiped) { onWiped(e); return; }
      setPhase('form');
      if (e instanceof HttpError && e.code === 'public_links_off') { void sharingStatus().then(setStatus, () => {}); return; }
      setError(e instanceof Error ? e.message : 'Could not make the link');
    }
  };

  const busy = phase === 'sealing' || phase === 'uploading';
  const off = status && !status.allowed;
  const footer = phase === 'done' || off
    ? <button type="button" onClick={onClose}>Done</button>
    : <><button type="button" className="btn-secondary" onClick={onClose} disabled={busy}>Cancel</button><button type="submit" disabled={!status || busy || !valid}>Create link</button></>;
  // The step-up dialog sits outside this one: its submit must not bubble into this form.
  return <><Dialog title={`Public link to ${name}`} onClose={onClose} onSubmit={() => { if (valid && !busy) void create(); }} footer={footer}>
    {!status && !error && <p role="status">Checking public links…</p>}
    {off && <Alert tone="info">{refusal(status.reason, status.until)}</Alert>}
    {status?.allowed && phase !== 'done' && <>
      <p>Anyone with the link can download this file, without an account, until it expires, reaches its download limit or you revoke it. Send it only to people you trust with the file.</p>
      <p className="hint">The file is encrypted in this browser first. Its key is the part of the link after #, which is never sent to the server, so the server cannot open the file or see its name.</p>
      <div className="form-row">
        <label className="field">Expires after (days)<input type="number" min={1} max={MAX_DAYS} step={1} required disabled={busy} value={Number.isNaN(days) ? '' : days} onChange={e => setDays(e.target.valueAsNumber)} /></label>
        <label className="field">Download limit<input type="number" min={1} max={MAX_DOWNLOADS} step={1} required disabled={busy} value={Number.isNaN(downloads) ? '' : downloads} onChange={e => setDownloads(e.target.valueAsNumber)} /></label>
      </div>
      <p className="hint">1 to {MAX_DAYS} days, default {DEFAULT_DAYS}; 1 to {MAX_DOWNLOADS} downloads. Downloads of all your links share 20 GB a month.</p>
      {phase === 'sealing' && <p role="status">Encrypting a copy…</p>}
      {phase === 'uploading' && <progress max={1} value={fraction} aria-label="Upload progress" />}
    </>}
    {phase === 'done' && <>
      <p>Anyone with this link can download the file until it expires, reaches its download limit or you revoke it in Settings → Files.</p>
      <label className="field">Public link<input readOnly className="font-mono" value={url} onFocus={e => e.target.select()} /></label>
      <div className="button-row"><button type="button" className="btn-secondary" onClick={() => void navigator.clipboard.writeText(url).then(() => setCopied(true), () => setError('Copy failed; select the link and copy it.'))}><Copy size={16} aria-hidden="true" />{copied ? 'Copied' : 'Copy'}</button></div>
    </>}
    {error && <Alert>{error}</Alert>}
  </Dialog>{stepUpNode}</>;
}
