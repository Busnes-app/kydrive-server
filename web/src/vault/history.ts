// The newest membership history this browser verified for each vault, kept in IndexedDB (a large
// group's outgrows local storage). A server restored from a backup may have lost the last records:
// the browser that holds them gives them back (VaultSession.giveBack). They hold no secret: signed
// records with keys wrapped to their members, public keys and public recovery chains. Every reader
// verifies them again, so damaged or changed ones open nothing.
export type History<R, K> = { records: R[]; keys: Record<string, K>; recovery: Record<string, unknown[]> };
export type Histories = {
  get(user: string, vault: string): Promise<unknown>;
  put(user: string, vault: string, history: History<unknown, unknown>): Promise<void>;
  // forget drops every history of the account (a wipe).
  forget(user: string): Promise<void>;
};

const STORE = 'history';
const name = (user: string, vault: string) => `${user}:${vault}`;

function run<T>(mode: IDBTransactionMode, work: (store: IDBObjectStore) => IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open('kydrive-vault-history', 1);
    open.onupgradeneeded = () => { open.result.createObjectStore(STORE); };
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const db = open.result, tx = db.transaction(STORE, mode), request = work(tx.objectStore(STORE));
      tx.oncomplete = () => { db.close(); resolve(request.result); };
      tx.onerror = tx.onabort = () => { db.close(); reject(tx.error); };
    };
  });
}

export const histories: Histories = {
  get: (user, vault) => run('readonly', s => s.get(name(user, vault)) as IDBRequest<unknown>),
  put: async (user, vault, history) => { await run('readwrite', s => s.put(history, name(user, vault))); },
  forget: async user => { await run('readwrite', s => s.delete(IDBKeyRange.bound(name(user, ''), name(user, '\uffff')))); },
};
