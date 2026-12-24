// The verified histories this browser keeps, so that opening a workspace after a reload need not
// read and verify all of one again. What is here is sealed by the WebAssembly (cmd/vault-browser
// stored_js.go) and never shown by itself: the check that uses it asks the witness as always.
// Nothing depends on it. Storage that is missing, full, slow or damaged only means that the whole
// history is read, so nothing here throws or keeps anybody waiting for long.
const DB = 'kydrive-vault-history', SEALED = 'sealed', USE = 'use';
// MAX_STORED bounds all of them together; the ones used longest ago go first.
export const MAX_STORED = 64 << 20;
const PATIENCE_MS = 2000;

type Use = { size: number; at: number };

const name = (user: string, vault: string) => `${user}:${vault}`;

function database(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open(DB, 1);
    open.onupgradeneeded = () => { open.result.createObjectStore(SEALED); open.result.createObjectStore(USE); };
    open.onsuccess = () => resolve(open.result);
    open.onerror = open.onblocked = () => reject(new Error('No storage'));
  });
}

// inOne runs work in one transaction over both stores: all of it is kept, or none. still is asked
// just before it starts: a transaction made earlier runs earlier, so forgetAll leaves nothing of
// one that began before it. The caller waits PATIENCE_MS at most; the work goes on.
async function inOne<T>(work: (sealed: IDBObjectStore, use: IDBObjectStore, done: (v: T) => void) => void, still = () => true): Promise<T | null> {
  const run = async () => {
    const db = await database();
    try {
      if (!still()) return null;
      return await new Promise<T | null>((resolve, reject) => {
        const tx = db.transaction([SEALED, USE], 'readwrite');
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

// stored is the sealed history of a workspace, or null.
export const stored = (user: string, vault: string): Promise<Uint8Array | null> => inOne<Uint8Array>((sealed, use, done) => {
  const got = sealed.get(name(user, vault));
  got.onsuccess = () => {
    if (!(got.result instanceof Uint8Array)) return;
    done(got.result);
    use.put({ size: got.result.length, at: Date.now() } satisfies Use, name(user, vault));
  };
});

// store keeps a workspace's sealed history in place of its older one, and makes room for it.
export async function store(user: string, vault: string, bytes: Uint8Array, still: () => boolean): Promise<void> {
  if (bytes.length > MAX_STORED) return;
  await inOne<null>((sealed, use) => {
    const keys = use.getAllKeys(), uses = use.getAll();
    uses.onsuccess = () => {
      const mine = name(user, vault);
      const others = keys.result.map((k, i) => ({ k, ...uses.result[i] as Use })).filter(o => o.k !== mine).sort((a, b) => a.at - b.at);
      let size = bytes.length + others.reduce((n, o) => n + o.size, 0);
      for (const o of others) {
        if (size <= MAX_STORED) break;
        size -= o.size;
        sealed.delete(o.k);
        use.delete(o.k);
      }
      sealed.put(bytes, mine);
      use.put({ size: bytes.length, at: Date.now() } satisfies Use, mine);
    };
  }, still);
}

// forget drops one workspace's history, and forgetAll every one, of every account: at sign-out
// and a wipe. Another account's next opening then only reads its history whole.
export async function forget(user: string, vault: string): Promise<void> {
  await inOne<null>((sealed, use) => { sealed.delete(name(user, vault)); use.delete(name(user, vault)); });
}
export async function forgetAll(): Promise<void> {
  await inOne<null>((sealed, use) => { sealed.clear(); use.clear(); });
}
