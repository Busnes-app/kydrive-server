import { useEffect, useSyncExternalStore } from 'react';
import { Alert } from '../components/Alert';
import { isWipedAccount, onDeviceWiped } from './client';

// Files somebody chose that were not saved, and whose page no longer shows it: the folder or workspace
// closed or was left. They are named above whatever is on the screen until the person closes the notice.
// maybe: the connection was lost before the server said whether the file is saved.
type Unsaved = { where: string; name: string; maybe: boolean };

let user = ''; // whose files these are: an upload that ends after a sign-out tells the next account nothing
let files: readonly Unsaved[] = [];
let hidden = false; // a wiped browser keeps no names, only how many files there are, until the page reloads
const heard = new Set<() => void>();
const set = (next: readonly Unsaved[]) => { files = next; for (const hear of [...heard]) hear(); };
const listen = (hear: () => void) => { heard.add(hear); return () => { heard.delete(hear); }; };
const bare = (f: Unsaved): Unsaved => ({ ...f, where: '', name: '' });

export const addUnsaved = (of: string, where: string, name: string, maybe = false) => { if (of !== user) return; const f = { where, name, maybe }; set([...files, hidden ? bare(f) : f]); };
const begin = (id: string) => { user = id; hidden = isWipedAccount(id); set([]); };
onDeviceWiped(() => { hidden = true; set(files.map(bare)); });

const count = (n: number) => n === 1 ? '1 file you chose' : `${n} files you chose`;

export function UnsavedFiles({ user }: { user: string }) {
  useEffect(() => { begin(user); return () => begin(''); }, [user]);
  const list = useSyncExternalStore(listen, () => files);
  if (!list.length) return null;
  const groups = new Map<string, Unsaved[]>();
  for (const f of list) { const key = `${f.maybe}:${f.where}`; groups.set(key, [...groups.get(key) ?? [], f]); }
  return <div className="app-notice"><Alert>
    {[...groups].map(([key, of]) => {
      const { where, name, maybe } = of[0], place = where && ` in “${where}”`;
      const said = maybe ? `may not have been saved${place}. The connection was lost before that could be checked.` : `${of.length === 1 ? 'was' : 'were'} not saved${place}.`;
      return <div key={key}>
        <p>{of.length === 1 && name ? `“${name}”` : count(of.length)} {said}</p>
        {of.length > 1 && name && <ul className="unsaved-files">{of.map((f, i) => <li key={i}>{f.name}</li>)}</ul>}
      </div>;
    })}
    <button className="btn-link" onClick={() => set([])}>Close</button>
  </Alert></div>;
}
