import { useEffect, useState } from 'react';
import { Download, FileLock2 } from 'lucide-react';
import { names } from '../brand';
import { When } from '../components/When';
import { bytes, record } from './drive/client';
import { loadBridge } from '../vault/bridge';
import { saveAs } from '../vault/EncryptedDrive';
import { LegalFooter } from '../components/LegalFooter';
import { openLink, parseFragment } from '../vault/links';

const GONE = 'This link is not available.';

/**
 * ReportSlot is reserved for the Report button (docs/PUBLIC-LINKS.md, Report hook). It renders
 * nothing. A Report button that goes here may send the link key to the server only with the
 * reporter's explicit consent; this page sends only the link id.
 */
export function ReportSlot(_: { id: string }) { return null; }

// SharePage is /s/#<id>.<key>, opened without an account. main.tsx takes the fragment out of
// the address bar before any request; only the id ever goes to the server, and the file is
// saved only once the WebAssembly authenticated the whole download.
export function SharePage({ fragment }: { fragment: string }) {
  const link = parseFragment(fragment);
  const [info, setInfo] = useState<{ size: number; expires_at: number } | null>(null);
  const [message, setMessage] = useState(link ? '' : 'This link is incomplete. Copy the whole link, including everything after #.');
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState('');

  const get = (path: string) => fetch(`/api/public/${link!.id}${path}`, { credentials: 'omit', cache: 'no-store', redirect: 'error', referrerPolicy: 'no-referrer' });
  // 503 is the server, not the link: the link may still work in a few minutes.
  const refused = (r: Response) => setMessage(r.status === 429 ? 'Too many requests. Wait a minute and try again.'
    : r.status === 503 ? 'This link is temporarily unavailable. Try again in a few minutes.' : GONE);

  useEffect(() => {
    if (!link) return;
    let live = true;
    get('').then(async r => {
      if (!live) return;
      if (!r.ok) { refused(r); return; }
      const v: unknown = await r.json();
      if (record(v) && typeof v.size === 'number' && typeof v.expires_at === 'number') setInfo({ size: v.size, expires_at: v.expires_at }); else setMessage(GONE);
    }).catch(() => { if (live) setMessage('Could not reach the server. Try again.'); });
    return () => { live = false; };
    // The fragment never changes while the page is open.
  }, []);

  const download = async () => {
    setBusy(true); setMessage(''); setSaved('');
    try {
      const b = await loadBridge();
      const r = await get('/content');
      if (!r.ok) { refused(r); setInfo(null); return; }
      const { name, file } = await openLink(b, link!.key, r.body);
      saveAs(file, name);
      setSaved(name);
    } catch {
      setMessage('The file could not be opened. The link may be incomplete or the download was cut off. Try again.');
    } finally { setBusy(false); }
  };

  return <main className="guest-page">
    <div className="guest-brand"><img src="/app-icon.png" width={28} height={28} alt="" style={{ borderRadius: 8 }} />{names.drive}</div>
    <header><h1 className="page-title">A file shared with you</h1><p className="page-desc">Someone sent you a public link to an encrypted file.</p></header>
    {info && <section className="panel drive-empty">
      <FileLock2 size={32} aria-hidden="true" />
      <h3>Encrypted file, {bytes(info.size)}</h3>
      <p>The link works until <When value={info.expires_at} />, or until its download limit or its owner removes it. Your browser decrypts the file; the server never sees its name or contents. Only open files you expect.</p>
      <div className="button-row"><button disabled={busy} onClick={() => void download()}><Download size={16} aria-hidden="true" />{busy ? 'Downloading…' : 'Download'}</button></div>
      {saved && <p role="status">Saved {saved}.</p>}
      {link && <ReportSlot id={link.id} />}
    </section>}
    {message && <p role="status" className="alert alert-info">{message}</p>}
    <p className="guest-note">Shared through {names.drive}.</p>
    <LegalFooter notice />
  </main>;
}
