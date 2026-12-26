// The newest membership history this browser verified for each vault, kept in IndexedDB (a large
// group's outgrows local storage). A server restored from a backup may have lost the last records:
// the browser that holds them gives them back (VaultSession.giveBack). They hold no secret: signed
// records with keys wrapped to their members, public keys and public recovery chains. Every reader
// verifies them again, so damaged or changed ones open nothing. recovery holds the chains that prove a
// key the records name was replaced; chains everybody's, from the first record.
export type History<R, K> = { records: R[]; keys: Record<string, K>; recovery: Record<string, unknown[]>; chains?: Record<string, unknown[]> };
export type Histories = {
  get(user: string, vault: string): Promise<unknown>;
  put(user: string, vault: string, history: unknown): Promise<void>;
  // forget drops everything kept for the account, the record of downloads (export.ts) too (a wipe),
  // and refuses new entries, from every tab, until allow, at the account's next link.
  forget(user: string): Promise<void>;
  // drop removes single entries.
  drop(user: string, vaults: string[]): Promise<void>;
  allow(user: string): Promise<void>;
};

const STORE = 'history';
const name = (user: string, vault: string) => `${user}:${vault}`;
// wiped is the entry that refuses an account's histories. No account's own entries start like it.
const wiped = (user: string) => `:wiped:${user}`;

// run gives the request's result once its transaction is through. work may add requests to it.
function run<T>(mode: IDBTransactionMode, work: (store: IDBObjectStore) => IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open('kydrive-vault-history', 1);
    open.onupgradeneeded = () => { open.result.createObjectStore(STORE); };
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const db = open.result;
      const fail = (e: unknown) => { db.close(); reject(e instanceof Error ? e : new Error('The saved history is not available.')); };
      // A database without the store, as another program or a cut-off set-up leaves, throws here.
      try {
        const tx = db.transaction(STORE, mode), request = work(tx.objectStore(STORE));
        tx.oncomplete = () => { db.close(); resolve(request.result); };
        tx.onerror = tx.onabort = () => fail(tx.error);
      } catch (e) { fail(e); }
    };
  });
}

export const histories: Histories = {
  get: (user, vault) => run('readonly', s => s.get(name(user, vault)) as IDBRequest<unknown>),
  // In one transaction with the look at the mark: a wipe in another tab comes before or after both.
  put: async (user, vault, history) => {
    await run('readwrite', s => {
      const mark = s.get(wiped(user)) as IDBRequest<unknown>;
      mark.onsuccess = () => { if (mark.result === undefined) s.put(history, name(user, vault)); };
      return mark;
    });
  },
  forget: async user => {
    await run('readwrite', s => { s.put(true, wiped(user)); return s.delete(IDBKeyRange.bound(name(user, ''), name(user, '\uffff'))); });
  },
  drop: async (user, vaults) => { await run('readwrite', s => { for (const v of vaults.slice(1)) s.delete(name(user, v)); return s.delete(name(user, vaults[0])); }); },
  allow: async user => { await run('readwrite', s => s.delete(wiped(user))); },
};
