import { useEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { FolderOpen, RotateCcw, UserPlus } from 'lucide-react';
import { Alert } from '../components/Alert';
import { Dialog, useConfirm } from '../components/Dialog';
import { HttpError, list, person } from '../pages/drive/client';
import type { Person, Workspace } from '../pages/drive/client';
import { DeviceWiped, isGone, notChosen, otherKey } from './client';
import type { Candidate, Checked, FolderMember, Invite, PeopleFolder, VaultSession } from './client';
import { serial } from './serial';

// The pages of a folder that people share with each other (docs/VAULT-INTEGRATION.md, "People
// folders"). Nobody gets in, or gets a higher role, without a manager's click beside their key.

export const FOLDER = 'Shared folder';
export const titleOf = (f: PeopleFolder) => f.name || FOLDER;
// asWorkspace shows a folder to what works with workspaces: its ID is its vault's.
export const asWorkspace = (f: PeopleFolder): Workspace => ({ id: f.id, vault: f.id, name: titleOf(f), role: f.role, kind: 'shared', quota: 0, used: 0, trash_days: 0, keep_versions: 0, editors_share: false });
const words = (names: string[]) => names.length < 2 ? names.join('') : `${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`;
// short is the start of a key's fingerprint, enough to notice that it changed, not to prove whose it is.
const short = (fingerprint: string) => `key ${fingerprint.slice(0, 4)} ${fingerprint.slice(4, 8)}`.toUpperCase().replace('KEY', 'key');
const why = (e: unknown, otherwise: string) => e instanceof Error ? e.message : otherwise;
// nameOf is what to call somebody on the signed list, whatever the server says of them.
const nameOf = (m?: FolderMember) => m?.name || (m && isGone(m) ? 'Deleted account' : 'Somebody without a name');
const ROLES: Record<string, string> = { manager: 'Can manage people', editor: 'Can add and change files', reader: 'Can only read' };
// removedNews names whom this page took out by itself.
export const removedNews = (out: FolderMember[]) => {
  const named = out.filter(m => m.name).map(m => m.name), rest = out.length - named.length;
  return `Removed: ${words([...named, ...rest ? [rest === 1 ? 'one person whose account was deleted' : `${rest} people whose accounts were deleted`] : []])}. What is added from now on can’t be read by them.`;
};

// loadFolders lists the folders and then reads the names that this page has not read yet. With left a
// person waits for them, so it waits out a busy server, until left (VaultSession.again).
export async function loadFolders(session: VaultSession, show: (folders: PeopleFolder[]) => void, left?: () => boolean): Promise<void> {
  const folders = await (left ? session.again(() => session.peopleFolders(), left) : session.peopleFolders());
  if (left?.()) return;
  show(folders);
  for (const f of folders) if (f.name === null) {
    // One that a limit left unread is read with the next list, as after anything else that passes.
    f.name = await (left ? session.again(() => session.folderName(f, true), left).catch(e => { if (e instanceof HttpError && e.status === 429) return ''; throw e; }) : session.folderName(f));
    if (left?.()) return;
    show([...folders]);
  }
}

function Line({ name, address, fingerprint, safety, off, children, actions }: { name: string; address: string; fingerprint?: string; safety?: string; off?: boolean; children?: ReactNode; actions?: ReactNode }) {
  const [open, setOpen] = useState(false);
  return <li style={off ? { opacity: 0.6 } : undefined}>
    <div className="item-main">
      <span className="item-title">{name}</span>
      <span className="item-meta" style={{ overflowWrap: 'anywhere' }}>{[address, fingerprint && short(fingerprint)].filter(Boolean).join(' · ')}</span>
      {children}
      {open && <span className="item-meta">Safety number: <code style={{ overflowWrap: 'anywhere' }} data-testid="safety-number">{safety || 'unavailable for this key'}</code></span>}
    </div>
    <div className="item-actions">
      {fingerprint && <button type="button" className="btn-ghost btn-sm" aria-expanded={open} aria-label={`Safety number of ${name}`} onClick={() => setOpen(o => !o)}>Safety number</button>}
      {actions}
    </div>
  </li>;
}

type Found = { person: Person; who: Candidate | null };

// Choose finds colleagues, the first of them without typing, and shows the key of each. onFound hears
// of every key that was fetched, null for somebody without one.
function Choose({ session, without, first = [], onFound, warn, action }: { session: VaultSession; without: Set<string>; first?: Invite[]; onFound?: (found: Map<string, Candidate | null>) => void; warn?: (who: Candidate) => string | false; action: (who: Candidate) => ReactNode }) {
  const [q, setQ] = useState('');
  const [found, setFound] = useState<Found[] | null>(null);
  const [error, setError] = useState('');
  const chosenFirst = useRef(first), heard = useRef(onFound);
  heard.current = onFound;
  useEffect(() => {
    const text = q.trim();
    if ([...text].length === 1) return;
    let live = true;
    const timer = setTimeout(() => void (async () => {
      const people = await list(`/api/drive/people?q=${encodeURIComponent(text)}`, person);
      const missing = text ? [] : chosenFirst.current.filter(i => !people.some(p => p.id === i.user)).map(i => ({ id: i.user, name: i.name, username: '', key: true }));
      const all = [...missing, ...people], keys = await session.again(() => session.candidates(all.filter(p => p.key)), () => !live);
      if (!live) return;
      const found = all.map(p => ({ person: p, who: keys.find(k => k.user === p.id) ?? null }));
      setFound(found); setError(''); heard.current?.(new Map(found.map(f => [f.person.id, f.who])));
    })().catch(e => { if (live) { setFound([]); setError(why(e, 'People can’t be listed right now.')); } }), text ? 300 : 0);
    return () => { live = false; clearTimeout(timer); };
  }, [q, session]);
  const shown = found?.filter(f => !without.has(f.person.id));
  return <>
    <p>Names and addresses come from our server. To be sure it is really them, compare safety numbers first.</p>
    <label className="field">Find a person<input type="search" value={q} placeholder="Name or email address" onKeyDown={e => { if (e.key === 'Enter') e.preventDefault(); }} onChange={e => setQ(e.target.value)} /></label>
    {error && <Alert>{error}</Alert>}
    {shown && !error && !shown.length && <p className="empty-note">{q.trim() ? 'Nobody found.' : 'There is nobody else to add.'}</p>}
    {!!shown?.length && <ul className="item-list" aria-label="People you can add">{shown.map(({ person: p, who }) =>
      <Line key={p.id} name={p.name} address={p.address ?? p.username} fingerprint={who?.fingerprint} safety={who?.safety} off={!who || who.other} actions={who && !who.other && action(who)}>
        {!who && <span className="item-meta">{p.name} needs to open Drive once first</span>}
        {who?.other ? <span className="item-meta">{otherKey(p.name)}</span> : who && warn?.(who) && <Alert>{warn(who)}</Alert>}
      </Line>)}</ul>}
    {(found?.length ?? 0) >= 20 && <p className="hint">Type a name to find more people.</p>}
  </>;
}

const Manages = ({ name, on, busy, set }: { name: string; on: boolean; busy: boolean; set: (on: boolean) => void }) =>
  <label className="check"><input type="checkbox" aria-label={`${name} can also manage people`} disabled={busy} checked={on} onChange={e => set(e.target.checked)} /> Can also manage people</label>;

// NewFolder makes a folder and lets in the people ticked, each for the key shown when it was ticked.
export function NewFolder({ session, onClose, onMade }: { session: VaultSession; onClose: () => void; onMade: (id: string, joined: string[], missing: string) => void }) {
  const [name, setName] = useState('');
  const [chosen, setChosen] = useState<Map<string, { who: Candidate; manages: boolean }>>(new Map());
  // moved are those whose tick went away, because their key is not the one it was for any more.
  const [moved, setMoved] = useState<string[]>([]);
  const [step, setStep] = useState('');
  const [error, setError] = useState('');
  const [confirm, confirmNode] = useConfirm();
  const kept = useRef<Parameters<VaultSession['createPeopleFolder']>[1]>({});
  const set = (who: Candidate, value: { who: Candidate; manages: boolean } | null) => {
    setMoved(names => names.filter(n => n !== who.name));
    setChosen(m => { const next = new Map(m); if (value) next.set(who.user, value); else next.delete(who.user); return next; });
  };
  // A tick is for the key it was made beside. With another one it goes away, and nobody gets in by it.
  const compare = (found: Map<string, Candidate | null>) => {
    if (step) return;
    const other = [...chosen.values()].filter(({ who }) => found.has(who.user) && found.get(who.user)?.fingerprint !== who.fingerprint).map(({ who }) => who);
    if (!other.length) return;
    setChosen(m => new Map([...m].filter(([user]) => !other.some(o => o.user === user))));
    setMoved(names => [...new Set([...names, ...other.map(o => o.name)])]);
  };

  const create = async () => {
    const invites: Invite[] = [...chosen.values()].map(({ who, manages }) => ({ user: who.user, name: who.name, fingerprint: who.fingerprint, role: manages ? 'manager' : 'editor' }));
    if (session.isSaving()) { setError('Wait until your uploads are finished, then create the folder.'); return; }
    if (invites.length && !invites.some(i => i.role === 'manager') && !await confirm({ title: 'Nobody else can manage this folder', confirm: 'Create anyway',
      body: 'If you lose your account, nobody can add people and the folder may become read-only for good. Create anyway?' })) return;
    setError(''); setStep('Creating…');
    const joined: string[] = [];
    let made = '', missing = '';
    try {
      await serial(async () => {
        made = await session.createPeopleFolder(name.trim(), kept.current);
        session.expectVault(made, made, 'people');
        // Kept first: whoever can't be added is still named, whatever goes wrong from here on.
        session.invite(invites, made);
        await session.open(made);
        for (const i of invites) { setStep(`Adding ${i.name}…`); await session.letIn(i, false); joined.push(i.name); }
        await session.openAgain(made);
        session.confirmReduced(); // this page made it a moment ago: there is nothing earlier to compare with
      });
    } catch (e) {
      if (e instanceof DeviceWiped) return; // the page closes this dialog
      // The folder is there; its page says who is missing, and why.
      if (!made) { setStep(''); setError(why(e, 'The folder could not be made.')); return; }
      missing = why(e, 'Not everybody could be added.');
    }
    onMade(made, joined, missing);
  };

  return <><Dialog wide title="New shared folder" description="Everyone in it can open, add and change files. They are encrypted before they leave this browser." onClose={() => { if (!step) onClose(); }} onSubmit={() => void create()}
    footer={<>{step && <span role="status">{step}</span>}<button type="button" className="btn-secondary" disabled={!!step} onClick={onClose}>Cancel</button><button disabled={!!step || !name.trim()}>Create</button></>}>
    {/* Sent once without an answer, the folder may exist under this name. */}
    <label className="field">Folder name<input autoFocus required maxLength={255} value={name} disabled={!!step || !!kept.current.made} onChange={e => setName(e.target.value)} /></label>
    <Choose session={session} without={new Set()} onFound={compare} action={who => {
      const at = chosen.get(who.user);
      return <>{at && <Manages name={who.name} on={at.manages} busy={!!step} set={manages => set(who, { who: at.who, manages })} />}
        <label className="check"><input type="checkbox" aria-label={`Add ${who.name}`} disabled={!!step} checked={!!at} onChange={e => set(who, e.target.checked ? { who, manages: true } : null)} /> Add</label></>;
    }} />
    {moved.length > 0 && <Alert>{`The key of ${words(moved)} is not the one you ticked any more, so the tick is gone. Compare the new key before you tick again.`}</Alert>}
    {error && <Alert>{error}</Alert>}
  </Dialog>{confirmNode}</>;
}

const STATES: Record<string, string> = { paused: 'account is paused', off: 'account is switched off' };

// usePeopleChange runs one change of the people at a time and keeps what to say about it.
type Act = (work: () => Promise<unknown>, done?: string) => Promise<void>;
function usePeopleChange(session: VaultSession, act: Act) {
  const [busy, setBusy] = useState('');
  const [error, setError] = useState('');
  const [confirm, confirmNode] = useConfirm();
  const run = async (what: string, work: () => Promise<unknown>, done?: string) => {
    setBusy(what); setError('');
    try { await act(work, done); } catch (e) { setError(why(e, 'This change did not work.')); } finally { setBusy(''); }
  };
  const remove = async (user: string, name: string) => {
    if (await confirm({ title: `Remove ${name} from this folder?`, confirm: 'Remove', danger: true, body: `${name} can open nothing that is added from then on. What ${name} already has stays readable for them.` }))
      void run(`Removing ${name}…`, () => session.removePerson(user), `${name} was removed. They can’t read what is added from now on.`);
  };
  return { busy, error, run, remove, confirmNode };
}
const RemoveButton = ({ name, busy, onClick }: { name: string; busy: boolean; onClick: () => void }) =>
  <button type="button" className="btn-danger-quiet btn-sm" disabled={busy} aria-label={`Remove ${name} from folder`} onClick={onClick}>Remove from folder</button>;

// Restored asks a manager who is in the folder, after a restore: nobody writes in it before. list is
// the hash of the signed list that checked comes from. Names are the server's, as everywhere here.
export function Restored({ session, list, members, checked, user, act }: { session: VaultSession; list: string; members: FolderMember[]; checked: Checked[]; user: string; act: Act }) {
  const { busy, error, run, remove, confirmNode } = usePeopleChange(session, act);
  const at = (id: string) => members.find(m => m.user_id === id), me = at(user);
  const role = (r?: string) => <span className="item-meta">{ROLES[r ?? '']}</span>;
  return <section className="panel" aria-labelledby="restored-heading" style={{ marginBottom: '1rem' }}>
    <h2 id="restored-heading">This folder was restored from a backup</h2>
    <p>People who left or were removed since then may be in it again. Check who is in it. Until then nobody can add or change files.</p>
    {error && <Alert>{error}</Alert>}
    <ul className="item-list" aria-label="People to check">
      <Line name={`${me?.name || 'You'} (you)`} address={me?.address ?? ''}>{role(me?.role)}</Line>
      {checked.map(c => {
        const m = at(c.user), name = nameOf(m);
        return <Line key={c.user} name={name} address={m?.address ?? ''} fingerprint={c.fingerprint} safety={c.safety} off={!!m && isGone(m)}
          actions={!(m && isGone(m)) && <RemoveButton name={name} busy={!!busy} onClick={() => void remove(c.user, name)} />}>{role(c.role)}</Line>;
      })}
    </ul>
    <div className="button-row"><button disabled={!!busy || members.some(m => isGone(m) && m.user_id !== user)} onClick={() => void run('Saving…', () => session.confirmPeople(list), 'Files can be added and changed again.')}>These people are right</button>
      {busy && <span role="status">{busy}</span>}</div>
    {confirmNode}
  </section>;
}

// People shows who is in the folder, and lets its managers change that. checked is the signed list, so
// it says who is in it and what they may do; members only names them. unconfirmed: after a restore a
// manager can only take people out until they said who is in it (Restored).
export function People({ session, folder, members, checked, user, manager, unconfirmed, invited, act, onVerify, onClose }: {
  session: VaultSession; folder: string; members: FolderMember[]; checked: Checked[]; user: string; manager: boolean; unconfirmed: boolean; invited: Invite[];
  act: Act; onVerify: (p: Checked) => void; onClose: () => void;
}) {
  // manages is what was ticked beside a key. A tick counts for that key only, a tick taken away for the person.
  const [manages, setManages] = useState<Record<string, boolean>>({});
  const beside = (who: Candidate) => `${who.user} ${who.fingerprint}`;
  // Somebody chosen with the new folder keeps the role chosen then, as long as the key is the same. With
  // another one a manager says first that this is the person.
  const otherThanChosen = (who: Candidate) => invited.some(i => i.user === who.user && i.fingerprint !== who.fingerprint);
  const unticked = (user: string) => Object.entries(manages).some(([key, on]) => !on && key.startsWith(`${user} `));
  const managing = (who: Candidate) => manages[beside(who)] ?? (invited.find(i => i.user === who.user)?.role !== 'editor' && !unticked(who.user));
  const { busy, error, run, remove, confirmNode } = usePeopleChange(session, act);
  const at = (id: string) => members.find(m => m.user_id === id), me = at(user), changes = manager && !unconfirmed;
  return <><Dialog wide title={`People in ${folder}`} onClose={onClose} footer={<>{busy && <span role="status">{busy}</span>}<button type="button" className="btn-secondary" onClick={onClose}>Done</button></>}>
    {error && <Alert>{error}</Alert>}
    <p>Compare a person’s safety number with them in person or on a call you trust; they see the same number for you.</p>
    <ul className="item-list" aria-label="People in this folder">
      <Line name={`${me?.name || 'You'} (you)`} address={me?.address ?? ''}>{manager && <span className="item-meta">{ROLES.manager}</span>}</Line>
      {checked.map(c => {
        const m = at(c.user), name = nameOf(m), gone = !!m && isGone(m), state = STATES[m?.state ?? ''];
        return <Line key={c.user} name={name} address={m?.address ?? ''} fingerprint={c.fingerprint} safety={c.safety} off={gone} actions={!gone && <>
          {!c.verified && c.safety && <button type="button" className="btn-ghost btn-sm" disabled={!!busy} aria-label={`Mark ${name} as verified`} onClick={() => onVerify(c)}>Mark as verified</button>}
          {changes && <button type="button" className="btn-secondary btn-sm" disabled={!!busy} aria-label={c.role === 'manager' ? `Stop ${name} managing people` : `Let ${name} manage people`}
            onClick={() => void run('Saving…', () => session.setFolderRole(c, c.role === 'manager' ? 'editor' : 'manager'), c.role === 'manager' ? `${name} no longer manages people.` : `${name} can manage people now.`)}>{c.role === 'manager' ? 'Stop managing' : 'Let them manage'}</button>}
          {manager && <RemoveButton name={name} busy={!!busy} onClick={() => void remove(c.user, name)} />}
        </>}>
          <span className="item-meta">{gone ? 'Access stopped. Key change pending.' : [c.verified ? 'Verified' : 'Not verified', c.role === 'manager' && 'can manage people', c.role === 'reader' && 'can only read'].filter(Boolean).join(', ')}</span>
          {state && <span className="item-meta">{`${name}’s ${state}`}</span>}
        </Line>;
      })}
    </ul>
    {manager && unconfirmed && <p>This folder was restored from a backup. Until you have confirmed who is in it, you can only remove people.</p>}
    {changes && <section className="dialog-section" aria-labelledby="add-people-heading">
      <h3 id="add-people-heading">Add people</h3>
      <Choose session={session} without={new Set([user, ...checked.map(c => c.user)])} first={invited} warn={who => otherThanChosen(who) && notChosen(who.name)} action={who => otherThanChosen(who)
        ? <button type="button" className="btn-secondary btn-sm" disabled={!!busy} aria-label={`Use the new key of ${who.name}`} onClick={() => void run('Saving…', async () => session.chooseAgain(who))}>I compared them, use this key</button>
        : <>
        <Manages name={who.name} on={managing(who)} busy={!!busy} set={on => setManages(m => ({ ...m, [beside(who)]: on }))} />
        <button type="button" className="btn-secondary btn-sm" disabled={!!busy} aria-label={`Add ${who.name}`} onClick={() => void run(`Adding ${who.name}…`, () => session.letIn({ user: who.user, name: who.name, fingerprint: who.fingerprint, role: managing(who) ? 'manager' : 'editor' }), `${who.name} joined. Compare safety numbers.`)}><UserPlus size={16} aria-hidden="true" />Add</button>
      </>} />
    </section>}
  </Dialog>{confirmNode}</>;
}

// Notices says what holds the folder back, and what to do about it.
// unconfirmed: nobody may be added before a manager confirmed the list after a restore.
export function Notices({ members, user, manager, unconfirmed, tidying, invited, onPeople, onForgetInvited, onNewFolder }: {
  members: FolderMember[]; user: string; manager: boolean; unconfirmed: boolean; tidying: boolean; invited: Invite[]; onPeople: () => void; onForgetInvited: () => void; onNewFolder?: () => void;
}) {
  const gone = members.filter(m => isGone(m) && m.user_id !== user), left = gone.filter(m => m.state === 'left').map(nameOf), erased = gone.length - left.length;
  const managers = members.filter(m => m.role === 'manager' && !isGone(m)), active = managers.filter(m => m.state === 'active');
  const box = (children: ReactNode) => <div className="alert alert-warn" role="status" style={{ marginBottom: '1rem', display: 'block' }}>{children}</div>;
  if (!members.length) return null;
  if (!managers.length) return box(<>
    <p><strong>No one can manage this folder any more.</strong> You can still open and download everything, but nobody can add or change files. To go on, make a new shared folder, download the files here and upload them there. Tip: choose a second person who can manage the new folder.</p>
    {onNewFolder && <div className="button-row"><button className="btn-secondary" onClick={onNewFolder}>New shared folder</button></div>}
  </>);
  return <>
    {gone.length > 0 && box(<p>{[left.length > 0 && `${words(left)} ${left.length === 1 ? 'is' : 'are'} gone.`, erased > 0 && (erased === 1 ? 'Somebody’s account was deleted.' : `${erased} accounts were deleted.`)].filter(Boolean).join(' ')}{' '}
      {tidying ? 'Making a new key…' : manager ? 'Changes wait for a new key. Refresh to try again.' : 'Changes wait until a manager opens this folder.'}</p>)}
    {!active.length && box(<p>Nobody can manage this folder at the moment: {managers.length === 1 ? `${nameOf(managers[0])}’s account is` : 'the accounts of its managers are'} paused or switched off.</p>)}
    {manager && !unconfirmed && active.length === 1 && active[0].user_id === user && box(<>
      <p>You are the only one who can manage this folder. If you lose your account, it may become read-only for good.</p>
      <div className="button-row"><button className="btn-secondary" onClick={onPeople}>Choose a second manager</button></div></>)}
    {manager && !unconfirmed && invited.length > 0 && box(<>
      <p>Not in this folder yet: {words(invited.map(i => i.name))}.</p>
      <div className="button-row"><button className="btn-secondary" onClick={onPeople}>Add people</button><button className="btn-ghost" onClick={onForgetInvited}>Leave it</button></div></>)}
  </>;
}

// DeletedFolder is all that its managers see of a deleted folder.
export function DeletedFolder({ session, folder, onRestored }: { session: VaultSession; folder: PeopleFolder; onRestored: () => void }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const restore = async () => {
    setBusy(true); setError('');
    try { await session.restorePeopleFolder(folder.id); onRestored(); } catch (e) { setError(why(e, 'The folder could not be restored.')); setBusy(false); }
  };
  return <section className="page drive-page">
    <header className="ky-page-head drive-head"><h1 className="ky-page-title">{titleOf(folder)}</h1></header>
    {error && <div style={{ marginBottom: '1rem' }}><Alert>{error}</Alert></div>}
    <div className="panel drive-empty"><FolderOpen size={32} aria-hidden="true" /><h3>This folder was deleted</h3>
      <p>Nobody can open it. Somebody who manages it can restore it until deleted items are removed for good.</p>
      <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={() => void restore()}><RotateCcw size={16} aria-hidden="true" />Restore folder</button></div></div>
  </section>;
}

export const isLastManager = (e: unknown) => e instanceof HttpError && e.code === 'last_manager';
