import { useState } from 'react';
import { ShieldAlert } from 'lucide-react';
import { askForHelp } from '../brand';
import { Dialog } from '../components/Dialog';

const help = askForHelp[0].toUpperCase() + askForHelp.slice(1);
const NOW = {
  other: 'The server now shows a different one.',
  none: 'The server now shows none.',
  readable: 'The server now shows this workspace as not encrypted.',
};

// OtherVault is what a workspace shows when the server no longer gives it the encrypted folder this
// browser knows there (VaultSession.expectVault). onReplace is the way out, given to managers only and
// never for a workspace shown as not encrypted; nothing happens before they type the workspace's name.
export function OtherVault({ now, name, onCheck, onReplace, busy = false }: { now: keyof typeof NOW; name: string; onCheck: () => void; onReplace?: () => void; busy?: boolean }) {
  const [typed, setTyped] = useState<string | null>(null);
  const verb = now === 'none' ? 'Start a new encrypted folder' : 'Use the folder the server shows';
  return <section className="panel" role="alert" aria-labelledby="vault-other-heading">
    <h2 id="vault-other-heading"><ShieldAlert size={18} aria-hidden="true" /> This isn't the encrypted folder this browser knows</h2>
    <p>This browser opened another encrypted folder in this workspace before. {NOW[now]} Nothing was opened, and nothing was deleted.</p>
    <p>A server restored from a backup may have lost the folder. It is also possible that somebody replaced it. {help}{onReplace || now === 'readable' ? ' before you do anything here.' : ', or ask a manager of this workspace. Don\'t add files here.'}</p>
    <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={onCheck}>Check again</button>
      {onReplace && <button className="btn-danger" disabled={busy} onClick={() => setTyped('')}>{verb}…</button>}</div>
    {onReplace && typed !== null && <Dialog title={`${verb}?`} onClose={() => setTyped(null)}
      onSubmit={() => { if (typed.trim() === name) { setTyped(null); onReplace(); } }}
      footer={<><button type="button" className="btn-secondary" onClick={() => setTyped(null)}>Cancel</button><button className="btn-danger" disabled={busy || typed.trim() !== name}>{verb}</button></>}>
      <p>Continue only if you know that the server lost the folder this browser knows. The files in that folder won't be here. Nothing is deleted on the server.</p>
      <label className="field">Type the workspace name, {name}, to confirm<input autoFocus required autoComplete="off" value={typed} onChange={e => setTyped(e.target.value)} /></label>
    </Dialog>}
  </section>;
}
