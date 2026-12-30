import { useEffect, useRef, useState } from 'react';
import { Dialog } from '../components/Dialog';
import { Alert } from '../components/Alert';
import { bytes } from '../pages/drive/client';
import type { Workspace } from '../pages/drive/client';
import { askForHelp, names } from '../brand';
import { knownVault } from './known';
import type { VaultSession } from './client';
import { signInAfresh } from './signin';
import { COMPUTER, KEY, PHONE, Stopped, doneStore, intoFolder, intoZips, listText, missing, plan, save, saved, stillThere, unlisted, vaultOf } from './export';
import type { Done, DoneStore, Plan, Problem, Progress, Report, Source } from './export';

type Picker = (options: { mode: 'readwrite'; id: string }) => Promise<FileSystemDirectoryHandle>;
const picker = () => (window as unknown as { showDirectoryPicker?: Picker }).showDirectoryPicker?.bind(window);
const count = (n: number, one: string) => `${n.toLocaleString()} ${one}${n === 1 ? '' : 's'}`;

function List({ title, rows }: { title: string; rows: string[] }) {
  if (!rows.length) return null;
  return <details open={rows.length <= 20}><summary>{title} ({rows.length.toLocaleString()})</summary>
    <ul style={{ margin: 0, paddingLeft: '1.2em' }}>{rows.slice(0, 200).map((r, i) => <li key={i} style={{ overflowWrap: 'anywhere' }}>{r}</li>)}</ul>
    {rows.length > 200 && <p>The saved list has all of them.</p>}
  </details>;
}
const WAITING = 'The server is busy or does not answer. Waiting to go on…', ENDING = 'Stopping…';
const lines = (p: Problem[]) => p.map(x => `${x.path}: ${x.reason}`);
const ANOTHER_TAB = 'Another tab of this browser is already downloading your files. Go on there, or close it and try again.';
// alone runs work while no other tab of this browser downloads for the account: they share the record of
// what is saved, and one would overwrite the other's.
const alone = <T,>(user: string, work: () => Promise<T>): Promise<T> => navigator.locks.request(`kydrive-download:${user}`, { ifAvailable: true }, lock => { if (!lock) throw new Error(ANOTHER_TAB); return work(); }) as Promise<T>;

// lostNote names workspaces whose encrypted folder the server no longer shows.
export const lostNote = (lost: Workspace[]) => `Not included, because the server no longer shows the encrypted folder this browser knows there: ${lost.map(w => w.name).join(', ')}. ${askForHelp[0].toUpperCase()}${askForHelp.slice(1)}.`;

// FolderList says how far the list of the folders that people share is: nothing is missing from the
// download without a word.
export type FolderList = 'loading' | 'failed' | 'listed';

// DownloadAll saves the newest version of every file in the ticked workspaces (export.ts). It is a
// modal, since the page's one encryption session is busy with it. busy runs work after what the
// page is doing; saveAs starts a browser download; onClose says whether the page must open its own workspace again.
// release is the record of what is saved of one released workspace (ReleasedFiles.tsx), whose reader session is
// then: nothing of it is opened before the person has read what that means and said yes.
export function DownloadAll({ session, release, user, workspaces, folders = 'listed', busy, saveAs, onClose: closed }: ({ session: VaultSession; release?: undefined } | { session: Source; release: DoneStore }) & {
  user: string; workspaces: Workspace[]; folders?: FolderList; busy: <T>(work: () => Promise<T>) => Promise<T>; saveAs: (blob: Blob, name: string) => void; onClose: (moved: boolean) => void;
}) {
  const places = workspaces.filter(w => w.role && w.vault), others = workspaces.filter(w => w.role && !w.vault);
  // lost: this browser knows an encrypted folder there that the server no longer shows.
  const lost = others.filter(w => knownVault(user, w.id) !== null), plain = others.filter(w => !lost.includes(w) && (w.items ?? 0) > 0);
  const pick = picker(), limits = pick ? { file: Infinity, zip: 0 } : matchMedia('(hover: none)').matches ? PHONE : COMPUTER;
  // Everything is included but what the person took out: a folder may be listed only after the dialog opened.
  const [left, setLeft] = useState<Set<string>>(new Set());
  const ticked = new Set(places.filter(w => !left.has(w.id)).map(w => w.id));
  const [found, setFound] = useState<Plan | null>(null);
  const [done, setDone] = useState<Done>({});
  // accepted: the questions of each vault the person answered with yes (Problem.ask).
  const [accepted, setAccepted] = useState<Record<string, string[]>>({});
  const [resume, setResume] = useState(true);
  const [step, setStep] = useState<'choose' | 'looking' | 'ready' | 'saving' | 'end'>('choose');
  const [progress, setProgress] = useState<Progress>({ files: 0, bytes: 0, name: '', waiting: false });
  const [part, setPart] = useState<{ zip: Blob; name: string; next: () => void } | null>(null);
  const [report, setReport] = useState<Report | null>(null);
  const [message, setMessage] = useState('');
  // again: the sign-in ended, and a new one goes on.
  const [again, setAgain] = useState(false);
  // now: the person stopped it. gone: nobody is here to save a zip any more. part declines the one offered.
  const stop = useRef({ now: false, gone: false, part: () => {} });
  const [ending, setEnding] = useState(false);
  const halt = () => { stop.current.now = true; setEnding(true); };
  // Leaving the page's view ends the download too.
  useEffect(() => {
    const s = stop.current;
    s.now = s.gone = false;
    return () => { s.now = s.gone = true; s.part(); };
  }, []);
  // moved: other workspaces were opened, so the page's own must be opened again.
  const moved = useRef(false), onClose = () => closed(moved.current);
  const running = step === 'looking' || step === 'saving';
  useEffect(() => {
    if (!running) return;
    const warn = (e: BeforeUnloadEvent) => { e.preventDefault(); e.returnValue = ''; };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [running]);

  const [read, setRead] = useState(false);
  const store = release ?? doneStore(session, pick ? 'folder' : 'zip');
  const look = async (yes = accepted) => {
    stop.current.now = false; setEnding(false); setProgress({ files: 0, bytes: 0, name: '', waiting: false }); moved.current = true; setStep('looking'); setMessage(''); setAgain(false);
    try {
      const [p, had] = await alone(user, async () => { const had = await store.get(); return [await busy(() => plan(session, places.filter(w => ticked.has(w.id)).map(w => ({ workspace: w.id, vault: w.vault!, kind: w.id === w.vault ? 'people' : 'workspace', name: w.name, accepted: yes[w.vault!] })), limits.file, { stopped: () => stop.current.now, waiting: now => setProgress(p => ({ ...p, waiting: now })) }, had)), had] as const; });
      setDone(had); setResume(true); setFound(p); setStep('ready');
    } catch (e) {
      if (!(e instanceof Stopped) || e.why) setMessage(e instanceof Error ? e.message : 'The files could not be listed.');
      setAgain(e instanceof Stopped && e.why === 'signin'); setStep('choose');
    }
  };

  // What the person can answer, each kind with its own words, as the files view asks it.
  const asks = found?.closed.filter(c => c.ask) ?? [], some = (test: (ask: string) => boolean) => asks.filter(c => test(c.ask!));
  const asked = some(a => a !== 'recheck' && !a.startsWith(KEY)), keys = some(a => a.startsWith(KEY)), records = some(a => a === 'recheck');
  const include = (chosen: Problem[]) => {
    const yes = { ...accepted };
    for (const c of chosen) yes[c.vault!] = [...yes[c.vault!] ?? [], c.ask!];
    setAccepted(yes); void look(yes);
  };
  const question = (title: string, rows: Problem[], button: string, danger = false, more?: string) => rows.length > 0 && <div className="alert alert-warn"><div className="stack" style={{ gap: '.6rem', justifyItems: 'start' }}><p style={{ margin: 0 }}>{title}</p>
    <ul style={{ margin: 0, paddingLeft: '1.2em' }}>{rows.map((c, i) => <li key={i} style={{ overflowWrap: 'anywhere' }}>{c.path}: {c.reason}</li>)}</ul>
    {more && <p style={{ margin: 0 }}>{more}</p>}
    <button type="button" className={danger ? 'btn-danger' : 'btn-secondary'} onClick={() => include(rows)}>{button}</button></div></div>;
  const signIn = again && <button type="button" className="btn-secondary" onClick={() => void signInAfresh().catch(e => setMessage(e instanceof Error ? e.message : 'Sign out failed. Try again.'))}>Sign in again</button>;
  const earlier = found ? found.files.filter(f => saved(done, f)).length : 0;
  const start = async () => {
    if (!found) return;
    setMessage('');
    let root: FileSystemDirectoryHandle | null = null;
    // The browser's own window; closing it changes nothing.
    if (pick) try { root = await pick({ mode: 'readwrite', id: 'drive-download' }); } catch (e) { if (!(e instanceof DOMException && e.name === 'AbortError')) setMessage('This browser did not allow writing to that folder. Choose another one.'); return; }
    stop.current.now = false; setEnding(false); setStep('saving');
    try { await alone(user, () => run(found, root)); } catch (e) { setMessage(e instanceof Error ? e.message : 'The download could not start.'); setStep('ready'); }
  };
  const run = async (found: Plan, root: FileSystemDirectoryHandle | null) => {
    // Another tab may have saved more since the lists were read.
    const all = await store.get(), rest = unlisted(all, found);
    const before = root ? await stillThere(root, found.files, all) : resume ? all : {};
    const day = new Date().toLocaleDateString('sv'), going = Object.keys(before).length > 0;
    // The last zip is offered after a stop too, once: it can hold many files.
    let declined = false;
    const give = (zip: Blob, n: number) => new Promise<void>((resolve, reject) => {
      const no = () => { declined = true; stop.current.now = true; setPart(null); reject(new Stopped('You stopped it.')); };
      if (stop.current.gone || declined) { no(); return; }
      stop.current.part = no;
      setPart({ zip, name: `${names.drive} ${day}${going ? ' continued' : ''} ${n}.zip`, next: () => { stop.current.part = () => {}; setPart(null); resolve(); } });
    });
    // The zip files saved before hold the folders of their workspaces; one chosen since brings its own.
    const had = new Set(Object.keys(before).map(vaultOf));
    const r = await busy(() => save(session, root ? found : { ...found, folders: found.folders.filter(d => !had.has(found.roots[d[0]])) }, root ? intoFolder(root) : intoZips(limits.zip, give),
      { each: !!release, done: { ...before }, keep: done => store.put({ ...rest, ...done }), stopped: () => stop.current.now, on: setProgress }));
    // A complete set of zip files: the next download of these workspaces starts afresh.
    if (!root && !r.stopped && !missing(r) && !r.closed.length) await store.put(rest);
    if (root) await list(root, r).catch(() => {});
    setPart(null); setReport(r); setAgain(r.signIn === true); setStep('end');
  };
  const listName = () => `Download list ${new Date().toLocaleString('sv').replace(/:/g, '.')}.txt`;
  const listBlob = (r: Report) => new Blob([listText(r, names.drive)], { type: 'text/plain' });
  const list = async (root: FileSystemDirectoryHandle, r: Report) => {
    const out = await (await root.getFileHandle(listName(), { create: true })).createWritable();
    await out.write(listBlob(r)); await out.close();
  };

  const title = release ? 'Save the files of this workspace' : 'Download all my files';
  if (step === 'choose' && release) return <Dialog title={title} description="This opens the workspace as it was at the backup, to read only. Changes made after the backup are not in it." onClose={onClose}
    onSubmit={() => void look()} footer={<><button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>{signIn}<button disabled={!read}>Open the older copy</button></>}>
    <ul style={{ margin: 0, paddingLeft: '1.2em' }}>
      <li><strong>The files are saved without encryption.</strong> Anyone who can use this computer or phone can read them. Upload them to a new workspace, then delete them here.</li>
      <li>Only the newest version of each file comes along. Older versions and the trash don’t.</li>
      <li>Old links to these files won’t work.</li>
      <li>The next step shows how much space the files need, and what can’t be saved.</li>
      <li>This workspace is not deleted. It stays stored and closed until your organization is deleted or {names.drive} offers to delete it.</li>
    </ul>
    <label className="check"><input type="checkbox" checked={read} onChange={e => setRead(e.target.checked)} /><span>I have read this and want to open the older copy</span></label>
    {!pick && <p>This browser saves zip files of about {bytes(limits.zip)}, one after the other, and single files up to {bytes(limits.file)}. For a large workspace, use Chrome or Edge on a computer: they save straight into a folder.</p>}
    {message && <Alert>{message}</Alert>}
  </Dialog>;
  if (step === 'choose') return <Dialog title={title} description="The newest version of every file, with its real name and folders. Files in the trash and older versions are not included." onClose={onClose}
    onSubmit={() => void look()} footer={<><button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>{signIn}<button disabled={!ticked.size || folders === 'loading'}>Continue</button></>}>
    {places.map(w => <label key={w.id} className="check"><input type="checkbox" checked={ticked.has(w.id)} onChange={e => { const next = new Set(left); if (e.target.checked) next.delete(w.id); else next.add(w.id); setLeft(next); }} /><span>{w.name}</span></label>)}
    {folders === 'loading' && <p role="status">Looking for your shared folders…</p>}
    {folders === 'failed' && <Alert>Your shared folders are not included, because they can’t be listed right now. Try again later to get them too.</Alert>}
    {lost.length > 0 && <Alert>{lostNote(lost)}</Alert>}
    {plain.length > 0 && <p>Not included, because their files are not end-to-end encrypted: {plain.map(w => w.name).join(', ')}.</p>}
    <p className="alert alert-warn">The files are saved without encryption. Anyone who can use this computer or phone can read them.</p>
    {!pick && <p>This browser saves zip files of about {bytes(limits.zip)}, one after the other, and single files up to {bytes(limits.file)}. For a large drive, use Chrome or Edge on a computer: they save straight into a folder.</p>}
    {message && <Alert>{message}</Alert>}
  </Dialog>;
  if (step === 'looking') return <Dialog title={title} onClose={halt} footer={<button type="button" className="btn-secondary" onClick={halt}>Stop</button>}><p role="status">{ending ? ENDING : progress.waiting ? WAITING : 'Reading the lists of files…'}</p></Dialog>;
  if (step === 'ready' && found) return <Dialog title={title} onClose={onClose} onSubmit={() => void start()} footer={<>
    <button type="button" className="btn-secondary" onClick={onClose}>Cancel</button>
    <button disabled={!found.files.length && !found.folders.length}>{pick ? 'Choose a folder and download' : 'Start download'}</button></>}>
    <p><strong>{count(found.files.length, 'file')}, {bytes(found.size)}</strong></p>
    {release && found.files.length > 0 && <p>You need at least {bytes(found.size)} of free space on this computer or phone. The files will lie there without encryption.</p>}
    <List title="Can't be saved" rows={lines(found.problems)} />
    {!pick && found.problems.length > 0 && <p>Chrome or Edge on a computer can save larger files.</p>}
    <List title="Workspaces that did not open" rows={lines(found.closed.filter(c => !c.ask))} />
    {question('Not included unless you say so:', asked, `Include ${asked.length === 1 ? 'it' : 'them'}`)}
    {question('Not included, because an encryption key changed:', keys, `Trust the new key${keys.length === 1 ? '' : 's'}`, true)}
    {question('Not included, because your device record refuses this browser:', records, 'Check this browser again', false, 'Do this only if your administrator told you they restored or reset your device record. If it is still refused after that, tell your administrator.')}
    <List title="Get another name" rows={found.renamed.map(r => `${r.from} → ${r.to}`)} />
    {pick ? <p>{earlier > 0 ? `This browser saved ${count(earlier, 'of these file')} before. Choose the same folder to go on: files that are still there are not saved again.` : 'Files that are already in the folder you choose are not changed.'}</p>
      : earlier > 0 && <label className="check"><input type="checkbox" checked={resume} onChange={e => setResume(e.target.checked)} /><span>Go on where the last download stopped: {count(earlier, 'file')} are in the zip files you saved.</span></label>}
    <p>{release ? 'Keep this page open until it finishes. While it is open you can stop and go on. After you close or reload it, a download starts from the beginning: choose a new, empty folder then.' : 'Keep this page open until it finishes. You can stop and go on later.'}</p>
    {message && <Alert>{message}</Alert>}
  </Dialog>;
  if (step === 'saving' && found) return <Dialog title={title} onClose={part ? () => {} : halt} closeButton={false} footer={part
    ? <><button type="button" className="btn-secondary" onClick={() => stop.current.part()}>{ending ? 'Don’t save it' : 'Stop without saving it'}</button><button type="button" autoFocus onClick={() => { saveAs(part.zip, part.name); part.next(); }}>Save {part.name}</button></>
    : <button type="button" className="btn-secondary" onClick={halt}>Stop</button>}>
    <progress style={{ width: '100%' }} max={found.size || 1} value={progress.bytes} aria-label="Download progress" />
    <p>{progress.files.toLocaleString()} of {count(found.files.length, 'file')}, {bytes(progress.bytes)} of {bytes(found.size)}</p>
    {part ? <p role="status">A zip file of {bytes(part.zip.size)} is ready. {ending ? 'Save it to keep what was downloaded so far.' : 'Save it. After that, the download goes on, or ends if this was the last one.'}</p>
      : <p role="status" style={{ overflowWrap: 'anywhere' }}>{ending ? ENDING : progress.waiting ? WAITING : progress.name}</p>}
  </Dialog>;
  if (!report) return null;
  const lacking = missing(report);
  return <Dialog title={report.stopped ? 'Download stopped' : lacking || report.closed.length ? 'Download finished, with files missing' : 'Download finished'} onClose={onClose} closeButton={false} footer={<>
    <button type="button" className="btn-secondary" onClick={() => saveAs(listBlob(report), listName())}>Save this list</button>
    {(report.stopped || lacking > 0) && !again && <button type="button" className="btn-secondary" onClick={() => { setReport(null); void look(); }}>{report.stopped ? 'Go on' : 'Try the missing files again'}</button>}
    {signIn}
    <button type="button" onClick={onClose}>Close</button></>}>
    <p role="status">{(report.saved + report.earlier).toLocaleString()} of {count(report.total, 'file')} saved.{report.stopped && ` ${report.stopped}`}</p>
    {(report.problems.length > 0 || report.closed.length > 0) && <p>If files are missing or damaged, send this list to support.</p>}
    {message && <Alert>{message}</Alert>}
    <List title="Not saved" rows={lines(report.problems)} />
    <List title="Workspaces that did not open" rows={lines(report.closed)} />
    <List title="Saved under another name" rows={report.renamed.map(r => `${r.from} → ${r.to}`)} />
    {pick && <p>The list is in the folder too.</p>}
    {release && <p>Before you tell anyone that the new workspace is complete, compare it with this list. The old workspace stays stored and closed.</p>}
  </Dialog>;
}
