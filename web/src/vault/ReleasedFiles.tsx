import { useEffect, useMemo, useState } from 'react';
import type { Workspace } from '../pages/drive/client';
import type { VaultKind, VaultSession } from './client';
import { DownloadAll } from './DownloadAll';
import { pageStore } from './export';
import { ReleasedReader, releaseOf } from './released';
import type { Release } from './released';

// ReleasedFiles is what the page of a workspace that stays closed after a restore shows below that refusal:
// nothing, unless the server confirms that staff released it. To the manager it was released to it
// offers the older state for a download (rollback spec §5.4), to the other managers it says that
// somebody can read it. The workspace itself stays refused.
export function ReleasedFiles({ session, user, workspace, kind, busy, saveAs }: {
  session: VaultSession; user: string; workspace: Workspace; kind: VaultKind; busy: <T>(work: () => Promise<T>) => Promise<T>; saveAs: (blob: Blob, name: string) => void;
}) {
  const vault = workspace.vault!;
  const [release, setRelease] = useState<Release | null>(null);
  const [asked, setAsked] = useState(0);
  const [open, setOpen] = useState(false);
  const reader = useMemo(() => new ReleasedReader(session, vault, kind), [session, vault, kind]), store = useMemo(pageStore, [vault]);
  // No answer shows nothing: the refusal above stands either way.
  useEffect(() => {
    let live = true;
    releaseOf(session, vault).then(r => { if (live) setRelease(r); }, () => { if (live) setRelease(null); });
    return () => { live = false; };
  }, [session, vault, asked]);
  useEffect(() => () => reader.close(), [reader]);
  if (!release) return null;
  const until = new Date(release.until_ms).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' }), what = kind === 'people' ? 'folder' : 'workspace';
  if (!release.yours) return <section className="panel" aria-labelledby="vault-released-heading">
    <h2 id="vault-released-heading">Another manager can save these files</h2>
    <p>Support opened this {what} as it was at the backup for one other manager, until {until}. They can only read and save the files. If you did not expect this, tell your administrator at once.</p>
  </section>;
  return <section className="panel" aria-labelledby="vault-released-heading">
    <h2 id="vault-released-heading">You can save the files</h2>
    <p>Support opened this {what} for you as it was at the backup, until {until}. You can read and save its files, and nothing else. Then make a new workspace, choose its members, and upload the files there.</p>
    <div className="button-row"><button type="button" onClick={() => setOpen(true)}>Save the files…</button></div>
    {open && <DownloadAll session={reader} release={store} user={user} workspaces={[workspace]} busy={busy} saveAs={saveAs} onClose={() => { reader.close(); setOpen(false); setAsked(n => n + 1); }} />}
  </section>;
}
