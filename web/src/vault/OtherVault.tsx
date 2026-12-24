import { useId, useState } from 'react';
import { ShieldAlert } from 'lucide-react';
import { askForHelp } from '../brand';
import { Dialog } from '../components/Dialog';

const help = askForHelp[0].toUpperCase() + askForHelp.slice(1);
const NOW = {
  other: ['a different one', 'somebody replaced it'],
  none: ['none', 'somebody removed it'],
  readable: ['', 'somebody changed the server'],
};

// OtherVault is what a workspace shows when the server no longer gives it the encrypted folder this
// browser knows there (VaultSession.expectVault). onReplace is the way out, given to managers only and
// never for a workspace shown as not encrypted; nothing happens before they type the workspace's name.
// where names the workspace on a page that shows several (Shared with me).
export function OtherVault({ now, name, where = 'this workspace', onCheck, onReplace, busy = false }: { now: keyof typeof NOW; name: string; where?: string; onCheck: () => void; onReplace?: () => void; busy?: boolean }) {
  const [typed, setTyped] = useState<string | null>(null);
  const heading = useId();
  const verb = now === 'none' ? 'Start a new encrypted folder' : 'Use the folder the server shows';
  const [shows, maybe] = NOW[now];
  return <section className="panel" role="alert" aria-labelledby={heading}>
    <h2 id={heading}><ShieldAlert size={18} aria-hidden="true" /> This isn't the encrypted folder this browser knows</h2>
    <p>This browser opened an encrypted folder in {where} before. The server now shows {shows || `${where} as not encrypted`}. Nothing was opened, and nothing was deleted.</p>
    <p>A server restored from a backup may have lost the folder. It is also possible that {maybe}. {help}{onReplace ? ' before you do anything here.' : now === 'readable' ? '. Don\'t add files here.' : ', or ask a manager of this workspace. Don\'t add files here.'}</p>
    <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={onCheck}>Check again</button>
      {onReplace && <button className="btn-danger" disabled={busy} onClick={() => setTyped('')}>{verb}…</button>}</div>
    {onReplace && typed !== null && <Dialog title={`${verb}?`} onClose={() => setTyped(null)}
      onSubmit={() => { if (!busy && typed.trim() === name) { setTyped(null); onReplace(); } }}
      footer={<><button type="button" className="btn-secondary" onClick={() => setTyped(null)}>Cancel</button><button className="btn-danger" disabled={busy || typed.trim() !== name}>{verb}</button></>}>
      <p>Continue only if you know that the server lost the folder this browser knows. The files in that folder won't be here. Nothing is deleted on the server.</p>
      <label className="field">Type the workspace name, {name}, to confirm<input autoFocus required autoComplete="off" value={typed} onChange={e => setTyped(e.target.value)} /></label>
    </Dialog>}
  </section>;
}
