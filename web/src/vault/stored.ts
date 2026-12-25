// The verified histories this browser keeps, so that opening a workspace after a reload need not
// read and verify all of one again. What is here is sealed by the WebAssembly (cmd/vault-browser
// stored_js.go) and never shown by itself: the check that uses it asks the witness as always.
// Nothing depends on it. Storage that is missing, full, slow or damaged only means that the whole
// history is read, so nothing here throws or keeps anybody waiting for long.
const DB = 'kydrive-vault-sealed', SEALED = 'sealed', USE = 'use';
// MAX_STORED bounds all of them together; the ones used longest ago go first.
export const MAX_STORED = 64 << 20;
const PATIENCE_MS = 2000;

// KEEPING is the mark every history here carries; one with another mark is as good as gone. So
// forgetAll takes effect at once and in every tab, by removing it: what an earlier session still
// writes carries the old mark. A session takes its mark (mark) when it is unlocked. FORGETTING says
// that the histories without the mark are still to be deleted.
const KEEPING = 'kydrive-vault-keeping', FORGETTING = 'kydrive-vault-forgetting';

type Use = { size: number; at: number; mark: string };

const name = (user: string, vault: string) => `${user}:${vault}`;
const current = () => { try { return localStorage.getItem(KEEPING); } catch { return null; } };

// mark is what a session unlocked now stores its histories with; '' stores none.
export function mark(): string {
  try {
    if (!current()) localStorage.setItem(KEEPING, crypto.randomUUID());
    return current() ?? '';
  } catch { return ''; }
}

// isMark is false once a sign-out, in any tab, ended the session with this mark.
export const isMark = (mine: string): boolean => mine !== '' && current() === mine;

function database(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open(DB, 1);
    open.onupgradeneeded = () => { open.result.createObjectStore(SEALED); open.result.createObjectStore(USE); };
    open.onsuccess = () => { open.result.onversionchange = () => { open.result.close(); }; resolve(open.result); };
    open.onerror = () => { reject(new Error('No storage')); }; // one that is blocked opens later, and is closed by inOne
  });
}

// inOne runs work in one transaction over both stores: all of it is kept, or none. The caller waits
// PATIENCE_MS at most; the work goes on, so it asks for the mark itself.
async function inOne<T>(mode: IDBTransactionMode, work: (sealed: IDBObjectStore, use: IDBObjectStore, done: (v: T) => void) => void): Promise<T | null> {
  const run = async () => {
    const db = await database();
    try {
      return await new Promise<T | null>((resolve, reject) => {
        const tx = db.transaction([SEALED, USE], mode);
        let value: T | null = null;
        tx.oncomplete = () => resolve(value);
        tx.onabort = tx.onerror = () => reject(tx.error ?? new Error('Not stored'));
        work(tx.objectStore(SEALED), tx.objectStore(USE), v => { value = v; });
      });
    } finally { db.close(); }
  };
  let timer: ReturnType<typeof setTimeout> | undefined;
  const patience = new Promise<null>(r => { timer = setTimeout(() => { r(null); }, PATIENCE_MS); });
  try { return await Promise.race([run(), patience]); } catch { return null; } finally { clearTimeout(timer); }
}

// stored is the sealed history of a workspace, or null. It is only read here, which works in a full
// storage too; that it was used is noted apart.
export async function stored(user: string, vault: string, mine: string): Promise<Uint8Array | null> {
  const key = name(user, vault);
  const got = await inOne<Uint8Array>('readonly', (sealed, use, done) => {
    const row = use.get(key) as IDBRequest<Use | undefined>, bytes = sealed.get(key) as IDBRequest<unknown>;
    bytes.onsuccess = () => { if (mine && row.result?.mark === mine && current() === mine && bytes.result instanceof Uint8Array) done(bytes.result); };
  });
  if (got) {
    void inOne<null>('readwrite', (_, use) => {
      const row = use.get(key) as IDBRequest<Use | undefined>;
      row.onsuccess = () => { if (row.result?.mark === mine) use.put({ ...row.result, at: Date.now() } satisfies Use, key); };
    });
  }
  return got;
}

// store keeps a workspace's sealed history in place of its older one, and makes room for it. Any with
// another mark go too: a tab that had not yet heard of a sign-out could have left one after it.
export async function store(user: string, vault: string, bytes: Uint8Array, mine: string): Promise<void> {
  if (!mine || bytes.length > MAX_STORED) return;
  await inOne<null>('readwrite', (sealed, use) => {
    const keys = use.getAllKeys(), uses = use.getAll();
    uses.onsuccess = () => {
      if (current() !== mine) return;
      const key = name(user, vault);
      const others = keys.result.map((k, i) => ({ k, ...uses.result[i] as Use })).filter(o => o.k !== key)
        .sort((a, b) => Number(a.mark === mine) - Number(b.mark === mine) || a.at - b.at);
      let size = bytes.length + others.reduce((n, o) => n + o.size, 0);
      for (const o of others) {
        if (o.mark === mine && size <= MAX_STORED) break;
        size -= o.size;
        sealed.delete(o.k);
        use.delete(o.k);
      }
      sealed.put(bytes, key);
      use.put({ size: bytes.length, at: Date.now(), mark: mine } satisfies Use, key);
    };
  });
}

// forget drops one workspace's history.
export async function forget(user: string, vault: string): Promise<void> {
  await inOne<null>('readwrite', (sealed, use) => { sealed.delete(name(user, vault)); use.delete(name(user, vault)); });
}

// forgetAll drops every history, of every account: another account's next opening then only reads
// its history whole. From its first line on none is used again or stored by a session from before,
// in any tab. Deleting them may take longer than anybody waits, or be cut off when the page goes
// away: finishForgetting, at the app's next start, does what is left.
export async function forgetAll(): Promise<void> {
  try { localStorage.removeItem(KEEPING); localStorage.setItem(FORGETTING, '1'); } catch { /* no storage, or none of it left */ }
  await sweep();
}
export async function finishForgetting(): Promise<void> {
  let left: string | null = null;
  try { left = localStorage.getItem(FORGETTING); } catch { /* no storage */ }
  if (left !== null) await sweep();
}
async function sweep() {
  const swept = await inOne<true>('readwrite', (sealed, use, done) => {
    const keys = use.getAllKeys(), uses = use.getAll();
    uses.onsuccess = () => {
      const now = current();
      keys.result.forEach((k, i) => { if (!now || (uses.result[i] as Use).mark !== now) { sealed.delete(k); use.delete(k); } });
      done(true);
    };
  });
  if (swept) localStorage.removeItem(FORGETTING);
}
