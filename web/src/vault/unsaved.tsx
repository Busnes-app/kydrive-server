import { useEffect, useSyncExternalStore } from 'react';
import { Alert } from '../components/Alert';
import { isWipedAccount, onDeviceWiped } from './client';

// Files somebody chose that were not saved, and whose page no longer shows it: the folder or workspace
// closed or was left. They are named above whatever is on the screen until the person closes the notice.
// maybe: the connection was lost before the server said whether the file is saved. folder: the browser could not
// list all of a dropped folder, so nobody knows the names of the files that are missing.
type Kind = 'file' | 'maybe' | 'folder';
type Unsaved = { where: string; name: string; kind: Kind };

let user = ''; // whose files these are: an upload that ends after a sign-out tells the next account nothing
let files: readonly Unsaved[] = [];
let hidden = false; // a wiped browser keeps no names, only how many files there are, until the page reloads
const heard = new Set<() => void>();
const set = (next: readonly Unsaved[]) => { files = next; for (const hear of [...heard]) hear(); };
const listen = (hear: () => void) => { heard.add(hear); return () => { heard.delete(hear); }; };
const bare = (f: Unsaved): Unsaved => ({ ...f, where: '', name: '' });

export const addUnsaved = (of: string, where: string, name: string, kind: Kind = 'file') => { if (of !== user) return; const f = { where, name, kind }; set([...files, hidden ? bare(f) : f]); };
const begin = (id: string) => { user = id; hidden = isWipedAccount(id); set([]); };
onDeviceWiped(() => { hidden = true; set(files.map(bare)); });

// A folder may lie inside the one that was chosen, so only files are said to be chosen.
const count = (n: number, folder: boolean) => `${n} ${folder ? 'folder' : 'file'}${n === 1 ? '' : 's'}${folder ? '' : ' you chose'}`;

export function UnsavedFiles({ user }: { user: string }) {
  useEffect(() => { begin(user); return () => begin(''); }, [user]);
  const list = useSyncExternalStore(listen, () => files);
  if (!list.length) return null;
  const groups = new Map<string, Unsaved[]>();
  for (const f of list) { const key = `${f.kind}:${f.where}`; groups.set(key, [...groups.get(key) ?? [], f]); }
  return <div className="app-notice"><Alert>
    {[...groups].map(([key, of]) => {
      const { where, name, kind } = of[0], one = of.length === 1, place = where && ` in “${where}”`;
      const said = kind === 'maybe' ? `may not have been saved${place}. The connection was lost before that could be checked.`
        : kind === 'folder' ? `could not be read completely. Files missing from ${one ? 'it' : 'them'} were not saved${place}.`
        : `${one ? 'was' : 'were'} not saved${place}.`;
      return <div key={key}>
        <p>{one && name ? `${kind === 'folder' ? 'The folder ' : ''}“${name}”` : count(of.length, kind === 'folder')} {said}</p>
        {!one && name && <ul className="unsaved-files">{of.map((f, i) => <li key={i}>{f.name}</li>)}</ul>}
      </div>;
    })}
    <button className="btn-link" onClick={() => set([])}>Close</button>
  </Alert></div>;
}
