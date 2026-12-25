import { useEffect, useRef, useState } from 'react';
import { Dialog } from '../components/Dialog';
import { Alert } from '../components/Alert';
import { bytes } from '../pages/drive/client';
import type { Workspace } from '../pages/drive/client';
import { askForHelp, names } from '../brand';
import { knownVault } from './client';
import type { VaultSession } from './client';
import { COMPUTER, PHONE, Stopped, doneStore, intoFolder, intoZips, listText, missing, plan, save, saved, stillThere } from './export';
import type { Done, Plan, Problem, Progress, Report } from './export';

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

// lostNote names workspaces whose encrypted folder the server no longer shows.
export const lostNote = (lost: Workspace[]) => `Not included, because the server no longer shows the encrypted folder this browser knows there: ${lost.map(w => w.name).join(', ')}. ${askForHelp[0].toUpperCase()}${askForHelp.slice(1)}.`;

// DownloadAll saves the newest version of every file in the ticked workspaces (export.ts). It is a
// modal, since the page's one encryption session is busy with it. busy runs work after what the
// page is doing; saveAs starts a browser download; onClose says whether the page must open its own workspace again.
export function DownloadAll({ session, user, workspaces, busy, saveAs, onClose: closed }: {
  session: VaultSession; user: string; workspaces: Workspace[]; busy: <T>(work: () => Promise<T>) => Promise<T>; saveAs: (blob: Blob, name: string) => void; onClose: (moved: boolean) => void;
}) {
  const places = workspaces.filter(w => w.role && w.vault), others = workspaces.filter(w => w.role && !w.vault);
  // lost: this browser knows an encrypted folder there that the server no longer shows.
  const lost = others.filter(w => knownVault(user, w.id) !== null), plain = others.filter(w => !lost.includes(w) && (w.items ?? 0) > 0);
  const pick = picker(), limits = pick ? { file: Infinity, zip: 0 } : matchMedia('(hover: none)').matches ? PHONE : COMPUTER;
  const [ticked, setTicked] = useState(() => new Set(places.map(w => w.id)));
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
  const stop = useRef({ now: false, part: () => {} });
  const [ending, setEnding] = useState(false);
  const halt = () => { stop.current.now = true; setEnding(true); stop.current.part(); };
  // Leaving the page's view ends the download too.
  useEffect(() => { stop.current.now = false; return halt; }, []);
  // moved: other workspaces were opened, so the page's own must be opened again.
  const moved = useRef(false), onClose = () => closed(moved.current);
  const running = step === 'looking' || step === 'saving';
  useEffect(() => {
    if (!running) return;
    const warn = (e: BeforeUnloadEvent) => { e.preventDefault(); e.returnValue = ''; };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [running]);

  const store = doneStore(session.kept, user, pick ? 'folder' : 'zip');
  const look = async (yes = accepted) => {
    stop.current.now = false; setEnding(false); setProgress({ files: 0, bytes: 0, name: '', waiting: false }); moved.current = true; setStep('looking'); setMessage('');
    try {
      const p = await busy(() => plan(session, places.filter(w => ticked.has(w.id)).map(w => ({ workspace: w.id, vault: w.vault!, name: w.name, accepted: yes[w.vault!] })), limits.file, { stopped: () => stop.current.now, waiting: now => setProgress(p => ({ ...p, waiting: now })) }));
      setDone(await store.get()); setResume(true); setFound(p); setStep('ready');
    } catch (e) { if (!(e instanceof Stopped)) setMessage(e instanceof Error ? e.message : 'The files could not be listed.'); setStep('choose'); }
  };

  const asked = found?.closed.filter(c => c.ask) ?? [];
  const include = () => {
    const yes = { ...accepted };
    for (const c of asked) yes[c.vault!] = [...yes[c.vault!] ?? [], c.ask!];
    setAccepted(yes); void look(yes);
  };
  const earlier = found ? found.files.filter(f => saved(done, f)).length : 0;
  const start = async () => {
    if (!found) return;
    setMessage('');
    let root: FileSystemDirectoryHandle | null = null;
    // The browser's own window; closing it changes nothing.
    if (pick) try { root = await pick({ mode: 'readwrite', id: 'drive-download' }); } catch (e) { if (!(e instanceof DOMException && e.name === 'AbortError')) setMessage('This browser did not allow writing to that folder. Choose another one.'); return; }
    stop.current.now = false; setStep('saving');
    const before = root ? await stillThere(root, found.files, done) : resume ? done : {};
    const day = new Date().toLocaleDateString('sv'), going = Object.keys(before).length > 0;
    const give = (zip: Blob, n: number) => new Promise<void>((resolve, reject) => {
      if (stop.current.now) { reject(new Stopped('You stopped it.')); return; }
      stop.current.part = () => { setPart(null); reject(new Stopped('You stopped it.')); };
      setPart({ zip, name: `${names.drive} ${day}${going ? ' continued' : ''} ${n}.zip`, next: () => { stop.current.part = () => {}; setPart(null); resolve(); } });
    });
    const r = await busy(() => save(session, root || !going ? found : { ...found, folders: [] }, root ? intoFolder(root) : intoZips(limits.zip, give),
      { done: { ...before }, keep: store.put, stopped: () => stop.current.now, on: setProgress }));
    // A finished set of zip files is complete: the next download starts afresh.
    if (!root && !r.stopped) await store.put({});
    if (root) await list(root, r).catch(() => {});
    setPart(null); setReport(r); setStep('end');
  };
  const listName = () => `Download list ${new Date().toLocaleString('sv').replace(/:/g, '.')}.txt`;
  const listBlob = (r: Report) => new Blob([listText(r, names.drive)], { type: 'text/plain' });
  const list = async (root: FileSystemDirectoryHandle, r: Report) => {
    const out = await (await root.getFileHandle(listName(), { create: true })).createWritable();
    await out.write(listBlob(r)); await out.close();
  };

  const title = 'Download all my files';
  if (step === 'choose') return <Dialog title={title} description="The newest version of every file, with its real name and folders. Files in the trash and older versions are not included." onClose={onClose}
    onSubmit={() => void look()} footer={<><button type="button" className="btn-secondary" onClick={onClose}>Cancel</button><button disabled={!ticked.size}>Continue</button></>}>
    {places.map(w => <label key={w.id} className="check"><input type="checkbox" checked={ticked.has(w.id)} onChange={e => { const next = new Set(ticked); if (e.target.checked) next.add(w.id); else next.delete(w.id); setTicked(next); }} /><span>{w.name}</span></label>)}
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
    <List title="Can't be saved" rows={lines(found.problems)} />
    {!pick && found.problems.length > 0 && <p>Chrome or Edge on a computer can save larger files.</p>}
    <List title="Workspaces that did not open" rows={lines(found.closed.filter(c => !c.ask))} />
    {asked.length > 0 && <div className="alert alert-warn"><div className="stack" style={{ gap: '.6rem', justifyItems: 'start' }}><p style={{ margin: 0 }}>Not included unless you say so:</p>
      <ul style={{ margin: 0, paddingLeft: '1.2em' }}>{asked.map((c, i) => <li key={i} style={{ overflowWrap: 'anywhere' }}>{c.path}: {c.reason}</li>)}</ul>
      <button type="button" className="btn-secondary" onClick={include}>Include {asked.length === 1 ? 'it' : 'them'}</button></div></div>}
    <List title="Get another name" rows={found.renamed.map(r => `${r.from} → ${r.to}`)} />
    {pick ? <p>{earlier > 0 ? `This browser saved ${count(earlier, 'of these file')} before. Choose the same folder to go on: files that are still there are not saved again.` : 'Files that are already in the folder you choose are not changed.'}</p>
      : earlier > 0 && <label className="check"><input type="checkbox" checked={resume} onChange={e => setResume(e.target.checked)} /><span>Go on where the last download stopped: {count(earlier, 'file')} are in the zip files you saved.</span></label>}
    <p>Keep this page open until it finishes. You can stop and go on later.</p>
    {message && <Alert>{message}</Alert>}
  </Dialog>;
  if (step === 'saving' && found) return <Dialog title={title} onClose={halt} closeButton={false} footer={part
    ? <><button type="button" className="btn-secondary" onClick={halt}>Stop</button><button type="button" autoFocus onClick={() => { saveAs(part.zip, part.name); part.next(); }}>Save {part.name}</button></>
    : <button type="button" className="btn-secondary" onClick={halt}>Stop</button>}>
    <progress style={{ width: '100%' }} max={found.size || 1} value={progress.bytes} aria-label="Download progress" />
    <p>{progress.files.toLocaleString()} of {count(found.files.length, 'file')}, {bytes(progress.bytes)} of {bytes(found.size)}</p>
    {part ? <p role="status">A zip file of {bytes(part.zip.size)} is ready. Save it to go on.</p>
      : <p role="status" style={{ overflowWrap: 'anywhere' }}>{ending ? ENDING : progress.waiting ? WAITING : progress.name}</p>}
  </Dialog>;
  if (!report) return null;
  const left = missing(report);
  return <Dialog title={report.stopped ? 'Download stopped' : left || report.closed.length ? 'Download finished, with files missing' : 'Download finished'} onClose={onClose} closeButton={false} footer={<>
    <button type="button" className="btn-secondary" onClick={() => saveAs(listBlob(report), listName())}>Save this list</button>
    {(report.stopped || left > 0) && <button type="button" className="btn-secondary" onClick={() => { setReport(null); void look(); }}>{report.stopped ? 'Go on' : 'Try the missing files again'}</button>}
    <button type="button" onClick={onClose}>Close</button></>}>
    <p role="status">{(report.saved + report.earlier).toLocaleString()} of {count(report.total, 'file')} saved.{report.stopped && ` ${report.stopped}`}</p>
    {(report.problems.length > 0 || report.closed.length > 0) && <p>If files are missing or damaged, send this list to support.</p>}
    <List title="Not saved" rows={lines(report.problems)} />
    <List title="Workspaces that did not open" rows={lines(report.closed)} />
    <List title="Saved under another name" rows={report.renamed.map(r => `${r.from} → ${r.to}`)} />
    {pick && <p>The list is in the folder too.</p>}
  </Dialog>;
}
