import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert } from '../components/Alert';
import { names } from '../brand';
import { change, list, record, response, workspace } from './drive/client';
import type { Workspace } from './drive/client';
import { SignInNotice } from './HostedSignIn';
import { vaultConfigFrom, vaultSession } from '../vault/client';
import { knownVault } from '../vault/known';
import type { VaultSession } from '../vault/client';
import { DownloadAll, lostNote } from '../vault/DownloadAll';
import { saveAs } from '../vault/EncryptedDrive';
import { currentKek, keyringScope, startSignIn, wrapFor } from '../vault/keyring';
import { signInAfresh } from '../vault/signin';

// ExportOnly is all an export-only sign-in shows (GET /api/auth/me export_only): the person's
// organization stopped, and they may still take their files out. Encrypted workspaces are opened
// and saved by DownloadAll over a read-only session; files that were never encrypted come from
// GET /api/export, which holds only the person's own My files.
// until is when the organization is deleted, if KyIdentity named a day.
//
// The server ends such a sign-in once the organization works again. The page looks for that (moved) and
// loads anew, which signs in as any visit does, so nobody who just paid stays here or has to sign out. It
// never leaves while a download is open. The regular look stops before the hour of the sign-in is over, so
// a forgotten page does not sign in again every hour.
const LOOK = 15_000, LOOK_FOR = 55 * 60_000;
export function ExportOnly({ user, until, onLogout, go = u => location.assign(u) }: { user: string; until?: string; onLogout: () => void; go?: (url: string) => void }) {
  const [places, setPlaces] = useState<Workspace[] | null>(null);
  const [session, setSession] = useState<VaultSession | null>(null);
  const [locked, setLocked] = useState(false);
  const [message, setMessage] = useState('');
  const [open, setOpen] = useState(false);
  // over: the person signs out, or the page is gone. A late answer must not sign them in again.
  const leave = useRef(go), downloading = useRef(false), over = useRef(false);
  leave.current = go; downloading.current = open;
  // moved reports whether this browser has another sign-in than this page's, or none, and then loads anew.
  // An outage or an organization that is not active now answers neither.
  const moved = useCallback(async () => {
    if (over.current) return false;
    const me: unknown = await fetch('/api/auth/me').then(r => r.ok ? r.json() : null).catch(() => null);
    if (over.current || downloading.current || !record(me) || typeof me.authenticated !== 'boolean' || me.authenticated && me.export_only === true && record(me.user) && me.user.id === user) return false;
    leave.current('/');
    return true;
  }, [user]);
  const fail = (e: unknown) => setMessage(e instanceof Error ? e.message : 'Your files could not be opened.');
  const lost = places?.filter(w => w.role && !w.vault && knownVault(user, w.id) !== null) ?? [], readable = places?.filter(w => !w.vault && !lost.includes(w) && (w.items ?? 0) > 0) ?? [];
  const other = readable.filter(w => w.role && w.kind === 'shared'), encrypted = places?.filter(w => w.role && w.vault) ?? [], plain = readable.some(w => w.kind === 'personal');

  useEffect(() => {
    let live = true;
    void (async () => {
      const found = await list('/api/export/workspaces', workspace);
      if (!live) return;
      setPlaces(found);
      if (!found.some(w => w.role && w.vault)) return;
      const config = vaultConfigFrom(await response(await fetch('/api/vault/config')));
      if (!config) throw new Error('This server can’t open encrypted files right now. Try again later.');
      const { kek } = await currentKek();
      if (!live) return;
      if (!kek) { setLocked(true); return; }
      const s = await vaultSession(user, { ...config, read_only: true });
      s.useKeyring(wrapFor(kek));
      if (!s.isUnlocked()) await s.unlockReading(body => change('/api/devices/approve', 'POST', body));
      if (live) setSession(s);
    })().catch(async e => { if (live && !await moved() && live) fail(e); });
    return () => { live = false; };
  }, [user, moved]);
  useEffect(() => { over.current = false; return () => { over.current = true; }; }, []);
  useEffect(() => {
    if (open) return;
    const since = Date.now(), look = () => { if (document.visibilityState === 'visible') void moved(); };
    const timer = setInterval(() => { if (Date.now() - since < LOOK_FOR) look(); }, LOOK);
    document.addEventListener('visibilitychange', look);
    return () => { clearInterval(timer); document.removeEventListener('visibilitychange', look); };
  }, [open, moved]);

  const unlock = () => void startSignIn('/', keyringScope()?.[0] ?? '', true).catch(fail);
  return <><SignInNotice title="Download your files" notice={encrypted.length > 0}>
    <p>{names.drive} is no longer active for your organization. You can still download your files here, but you can’t change them.</p>
    {until && <p className="alert alert-warn">Everything your organization stored here is deleted on {new Date(until).toLocaleString(undefined, { dateStyle: 'long', timeStyle: 'short' })}. Download your files before then.</p>}
    {message && <Alert>{message}</Alert>}
    {!places && !message && <p role="status">Looking for your files…</p>}
    {places && !encrypted.length && !plain && !other.length && !lost.length && <p role="status">There are no files to download.</p>}
    {encrypted.length > 0 && (locked
      ? <><p>Encrypted files open with the key {names.account} holds for you.</p><button type="button" onClick={unlock}>Unlock with {names.account}</button></>
      : <><button type="button" disabled={!session} onClick={() => void moved().then(left => { if (!left) setOpen(true); })}>Download all my files</button>
        {!session && !message && <p role="status">Opening your encrypted files…</p>}</>)}
    {plain && <><p>{encrypted.length > 0 ? 'Files in My files that are not end-to-end encrypted, with their older versions and the trash, are in a separate zip file.' : 'You get one zip file, with older versions and the trash.'}</p>
      <a className="btn-secondary" href="/api/export" onClick={e => { e.preventDefault(); void moved().then(left => { if (!left) go('/api/export'); }); }}>Download My files as a zip</a></>}
    {lost.length > 0 && <Alert>{lostNote(lost)}</Alert>}
    {other.length > 0 && <p>Not included, because their files are not end-to-end encrypted: {other.map(w => w.name).join(', ')}. Write to support if you need them.</p>}
    {encrypted.length > 0 && <p>This sign-in ends after one hour at most. If a download stops because of that, sign in again and start it again: it goes on where it stopped.</p>}
    <div style={{ display: 'flex', flexWrap: 'wrap', gap: '.6rem' }}>
      <button type="button" className="btn-secondary" onClick={() => { over.current = true; void signInAfresh().catch(e => { over.current = false; fail(e); }); }}>Sign in again</button>
      <button type="button" className="btn-secondary" onClick={() => { over.current = true; onLogout(); }}>Sign out</button>
    </div>
  </SignInNotice>
  {open && session && <DownloadAll session={session} user={user} workspaces={places ?? []} busy={work => work()} saveAs={saveAs} onClose={() => { downloading.current = false; setOpen(false); void moved(); }} />}</>;
}
