import { HttpError, record, response } from '../pages/drive/client';
import { fromBase64 } from './bridge';
import { VaultRefused, isItem } from './client';
import type { Item, VaultKind, VaultSession } from './client';
import type { Source } from './export';

// A workspace that stays closed after a restore, released by staff to one manager for a day (rollback
// spec §5.4). ReleasedReader is the only way of this page to its older state: it lists and reads files
// for the download (export.ts), and has nothing that writes. What it opened stands apart from the
// session's open workspace, and nothing of it is kept in this browser.

// Release is GET /api/vaults/{id}/release: until when, whether it is this account's, and whose it is.
export type Release = { until_ms: number; yours: boolean; user: string };

export const RELEASE_ENDED = 'The release of this workspace has ended. Ask support for a new one to go on.';

// releaseOf is the workspace's open release, null when this account hears of none.
export async function releaseOf(session: Pick<VaultSession, 'released'>, vault: string): Promise<Release | null> {
  const r = await session.released.get(`/api/vaults/${vault}/release`);
  if (r.status === 404) return null;
  const v = await response(r);
  if (!record(v) || typeof v.until_ms !== 'number' || typeof v.yours !== 'boolean' || typeof v.user !== 'string') throw new Error('Invalid release response');
  return { until_ms: v.until_ms, yours: v.yours, user: v.user };
}

const ended = (e: unknown) => e instanceof HttpError && e.status === 404 && e.code === 'release_ended';

export class ReleasedReader implements Source {
  private isOpen = false;
  private opening = 0; // opens under way
  private run = 0; // moves with every close, so an open that finishes after it stays closed
  constructor(private readonly session: VaultSession, private readonly vault: string, private readonly kind: VaultKind) {}

  get busy() { return this.session.busy; }
  private mine(vault: string) { if (vault !== this.vault) throw new VaultRefused('This is not the released workspace.'); }
  expectVault(workspace: string, vault: string) { this.mine(vault); this.session.expectKnown(workspace, vault); }

  // open asks the server for the release each time, before anything of the older state is read.
  async open(vault: string) {
    this.close();
    const run = this.run, wanted = () => { if (run !== this.run) throw new Error('The page was closed while the workspace opened.'); };
    this.opening++;
    try {
      await this.reachable(vault);
      wanted();
      // A close before the WebAssembly begins is seen by wanted there, a later one by the WebAssembly.
      await this.session.openReleased(vault, this.kind, wanted);
      wanted();
      this.isOpen = true;
    } finally { this.opening--; }
  }
  close() {
    this.run++;
    if (this.isOpen || this.opening) this.session.released.call('releasedClose');
    this.isOpen = false;
  }
  async loadTree() { /* open checked the files too */ }

  // Nothing about a released workspace can be answered with yes: what does not match is refused.
  async acknowledge() { throw new VaultRefused('A released workspace takes no confirmation.'); }
  acceptKey() { throw new VaultRefused('A released workspace takes no confirmation.'); }
  async recheck() { throw new VaultRefused('A released workspace takes no confirmation.'); }
  assurance() { return { reduced: false }; }
  confirmReduced() { /* it is never asked */ }

  list(parent: string): Item[] {
    const items = this.session.released.call<unknown[]>('releasedList', { Parent: parent });
    if (!Array.isArray(items) || !items.every(isItem)) throw new Error('Invalid vault response');
    return items;
  }
  all(): Item[] {
    const out: Item[] = [], queue = [''], seen = new Set<string>();
    while (queue.length) for (const it of this.list(queue.shift()!)) if (!seen.has(it.id)) { seen.add(it.id); out.push(it); if (it.kind === 'folder') queue.push(it.id); }
    return out;
  }

  // read is VaultSession.read over the release's route. The server checks the release again while it
  // sends and cuts the answer when it ended: then the file is incomplete, and openEnd refuses it.
  async read(vault: string, item: Item, write: (piece: Uint8Array) => Promise<void>) {
    this.mine(vault);
    const b = this.session.released;
    const r = await b.get(`/api/vaults/${vault}/release/files/${item.id}/versions/${item.latest}`);
    if (!r.ok) await response(r).catch(e => { throw ended(e) ? new VaultRefused(RELEASE_ENDED) : e; });
    const header = r.headers.get('KyDrive-Vault-Revision');
    if (!header) throw new Error('Invalid vault response');
    const manifest: unknown = JSON.parse(new TextDecoder().decode(fromBase64(header)));
    if (!record(manifest) || manifest.number !== item.latest) throw new Error('The server sent another version of this file than the verified one.');
    const handle = b.call<number>('releasedOpenBegin', { File: item.id, Number: item.latest, Manifest: manifest });
    const reader = r.body?.getReader();
    try {
      if (reader) for (;;) { const { done, value } = await reader.read(); if (done) break; await write(b.open(handle, value)); }
    } catch (e) { void reader?.cancel().catch(() => {}); b.call('streamClose', { Handle: handle }); throw e; }
    const last = b.call<string | null>('openEnd', { Handle: handle });
    if (last) await write(fromBase64(last));
  }

  // reachable says whether the server still confirms this account's release.
  async reachable(vault: string) {
    this.mine(vault);
    if (!(await releaseOf(this.session, vault))?.yours) throw new VaultRefused(RELEASE_ENDED);
  }
}
