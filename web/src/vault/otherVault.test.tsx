import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { FakeLocks, FakeVault } from './fake.test-support';
import { DeviceWiped, OtherVaultShown, VaultSession, archiveName, bindings, fingerprint, lockVaultSession, resetVaultSession } from './client';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');
const { Drive } = await import('../pages/Drive');
const { OtherVault } = await import('./OtherVault');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const PASSPHRASE = 'correct horse battery staple';
const TITLE = 'This isn\'t the encrypted folder this browser knows';
const known = (workspace: string, user = 'u1') => localStorage.getItem(`kydrive-vault-workspace:${user}:${workspace}`);
const know = (workspace: string, vault: string, user = 'u1') => localStorage.setItem(`kydrive-vault-workspace:${user}:${workspace}`, vault);
const given = (workspace: string) => Object.keys(localStorage).filter(k => k.startsWith(`kydrive-vault-workspace-was:u1:${workspace}:`)).map(k => localStorage.getItem(k));
const ws = (over: Partial<Workspace> = {}): Workspace => ({ id: 'w1', name: 'Team', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, ...over });

beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  fake.reduceUnfloored = true;
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch);
  const locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

async function session(): Promise<VaultSession> {
  const s = new VaultSession('u1', config, fake.bridge);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey(PASSPHRASE);
  s.recoverySaved();
  return s;
}
const view = async (s: VaultSession, workspace: string, vault: string) => { s.expectVault(workspace, vault); await s.open(vault); await s.loadTree(); };
// opened is a browser that knows the vault of w1, and another vault that it doesn't know anywhere.
async function opened() {
  const s = await session(), vault = await s.createWorkspaceVault('w1');
  await view(s, 'w1', vault); s.confirmReduced();
  const other = await s.createWorkspaceVault('w-other');
  s.lock(); await s.unlock(PASSPHRASE);
  fake.requests.length = 0;
  return { s, vault, other };
}
const unlock = async () => {
  fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
  fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
};
const confirmBy = (button: string, name: string) => {
  fireEvent.click(screen.getByRole('button', { name: `${button}…` }));
  const go = () => screen.getByRole('button', { name: button }) as HTMLButtonElement;
  expect(go().disabled).toBe(true);
  fireEvent.change(screen.getByLabelText(/Type the workspace name/), { target: { value: `${name}x` } });
  expect(go().disabled).toBe(true);
  fireEvent.submit(go().closest('form')!);
  fireEvent.change(screen.getByLabelText(/Type the workspace name/), { target: { value: name } });
  fireEvent.click(go());
};
const made = () => fake.requests.filter(r => r.method === 'POST' && r.url.endsWith('/records')).length;

describe('the vault this browser knows in a workspace', () => {
  it('is kept once the files are shown, not before the person opens them', async () => {
    const s = await session(), vault = await s.createWorkspaceVault('w1');
    await view(s, 'w1', vault);
    expect(known('w1')).toBeNull(); // the question is still open: Cancel keeps nothing
    s.confirmReduced();
    expect(known('w1')).toBe(vault);
    localStorage.removeItem('kydrive-vault-workspace:u1:w1'); // a browser that opened it before this was kept
    await view(s, 'w1', vault);
    expect(s.assurance().reduced).toBe(false);
    expect(known('w1')).toBe(vault);
  });

  it('is the only one that opens there, and opens nowhere else', async () => {
    const { s, vault, other } = await opened();
    expect(() => s.expectVault('w1', other)).toThrow(OtherVaultShown);
    expect(() => s.expectVault('w2', vault)).toThrow('knows this encrypted folder in another workspace');
    await expect(s.createWorkspaceVault('w1')).rejects.toBeInstanceOf(OtherVaultShown);
    expect(fake.requests).toEqual([]);
    expect(() => s.expectVault('w1', vault)).not.toThrow();
    expect(() => s.expectVault('w2', other)).not.toThrow();
  });

  it('stays when another tab kept it while this one was opening another', async () => {
    const { s, vault, other } = await opened();
    localStorage.removeItem('kydrive-vault-workspace:u1:w1');
    await view(s, 'w1', other);
    know('w1', vault);
    expect(() => s.confirmReduced()).toThrow(OtherVaultShown);
    expect(known('w1')).toBe(vault);
    await s.loadTree();
    expect(s.assurance().reduced).toBe(true); // still asked
  });

  it('is given up only for the very vault that was accepted, and only until the session is locked', async () => {
    const { s, vault, other } = await opened();
    s.giveVault('w1', '');
    expect(() => s.expectVault('w1', other)).toThrow(OtherVaultShown);
    s.giveVault('w1', other);
    expect(() => s.expectKnown('w1', '')).toThrow(OtherVaultShown);
    s.lock(); await s.unlock(PASSPHRASE);
    expect(() => s.expectVault('w1', other)).toThrow(OtherVaultShown);
    expect(known('w1')).toBe(vault);
  });

  it('names a vault this browser knows elsewhere before it asks for any choice', async () => {
    const { s, vault, other } = await opened();
    know('w2', other);
    expect(() => s.expectVault('w1', other)).toThrow('knows this encrypted folder in another workspace');
    s.giveVault('w1', other);
    expect(() => s.expectVault('w1', other)).toThrow('knows this encrypted folder in another workspace');
    expect(known('w1')).toBe(vault);
  });

  it('needs a new choice of none after a new vault failed, and after it was made', async () => {
    const { s } = await opened();
    s.giveVault('w1', '');
    vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch'); });
    await expect(s.createWorkspaceVault('w1')).rejects.toThrow('Failed to fetch');
    vi.stubGlobal('fetch', fake.fetch);
    expect(() => s.expectKnown('w1', '')).toThrow(OtherVaultShown);
    await expect(s.createWorkspaceVault('w1')).rejects.toBeInstanceOf(OtherVaultShown);
    expect(made()).toBe(0);
    s.giveVault('w1', '');
    const making = s.createWorkspaceVault('w1');
    expect(() => s.expectKnown('w1', '')).not.toThrow(); // the page may look again meanwhile
    const next = await making;
    expect(() => s.expectKnown('w1', '')).toThrow(OtherVaultShown);
    expect(() => s.expectVault('w1', next)).not.toThrow();
  });

  it('is not kept anew by a tab still open when another tab was told to forget everything', async () => {
    const { s, vault, other } = await opened();
    s.giveVault('w1', other);
    await view(s, 'w1', other);
    localStorage.clear();
    expect(() => s.confirmReduced()).toThrow(DeviceWiped);
    expect([localStorage.length, s.isUnlocked()]).toEqual([0, false]);
    expect(vault).not.toBe(other);
    // For good, in this page: another workspace doesn't link this browser again.
    const approve = vi.fn();
    expect(s.isWiped()).toBe(true);
    await expect(s.link(approve)).rejects.toBeInstanceOf(DeviceWiped);
    expect(approve).not.toHaveBeenCalled();
  });

  it('forgets nothing while another tab replaces this browser\'s key', async () => {
    const { s, other } = await opened();
    s.giveVault('w1', other);
    await view(s, 'w1', other);
    const archive = archiveName('u1', 1);
    localStorage.setItem(archive, 'the only copy'); localStorage.removeItem('kydrive-vault-key:u1');
    const before = { ...localStorage };
    expect(() => s.confirmReduced()).toThrow(DeviceWiped);
    expect([{ ...localStorage }, s.isUnlocked(), s.isWiped()]).toEqual([before, false, false]);
    expect(before[archive]).toBe('the only copy');
  });

  it('is asked for again at each refresh', async () => {
    const { s, vault, other } = await opened();
    await view(s, 'w1', vault);
    know('w1', other); // another tab gave it up
    fake.requests.length = 0;
    await expect(s.renew('w1', vault)).rejects.toBeInstanceOf(OtherVaultShown);
    expect(fake.requests).toEqual([]);
  });

  it('is not passed by a new vault that nobody chose in its place', async () => {
    const s = await session(), next = await s.createWorkspaceVault('w1'); // the browser knew none
    know('w1', 'known'); // another tab
    expect(() => s.expectVault('w1', next)).toThrow(OtherVaultShown);
  });

  it('is not passed by any vault while a new one is being made', async () => {
    const { s, other } = await opened();
    s.giveVault('w1', '');
    const making = s.createWorkspaceVault('w1');
    expect(() => s.expectKnown('w1', other)).toThrow(OtherVaultShown);
    await making;
  });

  it('forgets which vaults it was making when the session is locked', async () => {
    bindings.set('u1/w1', Promise.resolve('v'));
    await lockVaultSession();
    expect(bindings.size).toBe(0);
  });

  it('is each account\'s own', async () => {
    const { vault, other } = await opened();
    const theirs = new VaultSession('u2', config, fake.bridge);
    expect(() => theirs.expectVault('w1', other)).not.toThrow();
    expect(() => theirs.expectVault('w2', vault)).not.toThrow();
  });

  it('needs a new choice once an accepted one was used', async () => {
    const { s, vault, other } = await opened();
    s.giveVault('w1', other);
    await view(s, 'w1', other); s.confirmReduced();
    know('w1', vault); // another tab
    expect(() => s.expectVault('w1', other)).toThrow(OtherVaultShown);
  });

  it('goes with everything else when the device is wiped, the one given up too, and only this account\'s', async () => {
    const { s, vault, other } = await opened();
    s.giveVault('w1', other);
    await view(s, 'w1', other); s.confirmReduced();
    expect([known('w1'), given('w1')]).toEqual([other, [vault]]);
    know('w1', 'theirs', 'u2'); localStorage.setItem('kydrive-vault-workspace-was:u2:w1:1', 'theirs');
    s.useKeyring({ seal: async (_p, b) => b, open: async (_p, b) => b });
    vi.stubGlobal('fetch', async () => Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }));
    await expect(s.open(vault)).rejects.toThrow();
    expect(Object.keys(localStorage).filter(k => k.includes('-workspace')).sort()).toEqual(['kydrive-vault-workspace-was:u2:w1:1', 'kydrive-vault-workspace:u2:w1']);
  });
});

describe('a workspace whose vault changed', () => {
  const page = (over: Partial<Workspace>, on: { onBound?: () => void | Promise<void>; onPlaintext?: () => void } = {}) =>
    <EncryptedDrive workspace={ws(over)} user="u1" config={config} onBound={on.onBound ?? (() => {})} onPlaintext={on.onPlaintext ?? (() => {})} />;

  it('refuses another vault, and opens it for a manager who types the name and then still answers the question', async () => {
    const { vault, other } = await opened();
    const onBound = vi.fn();
    render(page({ vault: other }, { onBound }));
    await unlock();
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.getByText(/shows a different one\. Nothing was opened, and nothing was deleted/)).toBeTruthy();
    expect(screen.getByText(/A server restored from a backup may have lost the folder\. .*Tell your administrator before you do anything here/)).toBeTruthy();
    expect(onBound).toHaveBeenCalledTimes(1); // the list is read once more by itself
    expect(fake.requests.some(r => r.url.includes(other))).toBe(false);
    confirmBy('Use the folder the server shows', 'Team');
    expect(await screen.findByRole('heading', { name: 'Nothing earlier to compare with' })).toBeTruthy();
    expect([known('w1'), given('w1')]).toEqual([vault, []]);
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    expect([known('w1'), given('w1')]).toEqual([other, [vault]]);
    expect(fake.requests.some(r => r.method === 'DELETE')).toBe(false);
  });

  it('opens nothing when the server shows something else than what the manager saw', async () => {
    const { vault, other } = await opened();
    const give = vi.spyOn(VaultSession.prototype, 'giveVault');
    const { rerender } = render(page({ vault: other }));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    fireEvent.click(screen.getByRole('button', { name: 'Use the folder the server shows…' }));
    fireEvent.change(screen.getByLabelText(/Type the workspace name/), { target: { value: 'Team' } });
    const form = screen.getByRole('dialog').querySelector('form')!;
    rerender(page({}));
    fireEvent.submit(form);
    expect(await screen.findByText(/The server now shows none/)).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull(); // the name is typed again for what is shown now
    expect(give).not.toHaveBeenCalled();
    give.mockRestore();
    expect([known('w1'), made()]).toEqual([vault, 0]);
  });

  it('starts one new vault however often the choice is sent', async () => {
    await opened();
    const create = vi.spyOn(VaultSession.prototype, 'createWorkspaceVault'), give = vi.spyOn(VaultSession.prototype, 'giveVault'), onBound = vi.fn();
    render(page({}, { onBound }));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    onBound.mockClear();
    fireEvent.click(screen.getByRole('button', { name: 'Start a new encrypted folder…' }));
    fireEvent.change(screen.getByLabelText(/Type the workspace name/), { target: { value: 'Team' } });
    const form = screen.getByRole('dialog').querySelector('form')!;
    fireEvent.submit(form); fireEvent.submit(form);
    await waitFor(() => expect(onBound).toHaveBeenCalled());
    expect([create.mock.calls.length, give.mock.calls.length]).toEqual([1, 1]);
    create.mockRestore(); give.mockRestore();
  });

  it('asks again after a new vault failed and the workspace is opened once more', async () => {
    const { vault } = await opened();
    const { rerender } = render(page({}));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    const real = fake.fetch;
    vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => { if (o?.method === 'POST' && String(i).endsWith('/records')) throw new TypeError('Failed to fetch'); return real(i, o); });
    confirmBy('Start a new encrypted folder', 'Team');
    expect(await screen.findByText('Failed to fetch')).toBeTruthy();
    vi.stubGlobal('fetch', real);
    rerender(page({ id: 'w-known', vault }));
    expect(await screen.findByText(/knows this encrypted folder in another workspace/)).toBeTruthy();
    rerender(page({}));
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(made()).toBe(0);
  });

  it('reads the list again by itself only once while the server alternates, and once more for another workspace', async () => {
    const { other } = await opened();
    const onBound = vi.fn();
    const { rerender } = render(page({ vault: other }, { onBound }));
    await unlock();
    await screen.findByText(/shows a different one/);
    for (let i = 0; i < 3; i++) {
      rerender(page({}, { onBound }));
      await screen.findByText(/The server now shows none/);
      rerender(page({ vault: other }, { onBound }));
      await screen.findByText(/shows a different one/);
    }
    expect(onBound).toHaveBeenCalledTimes(1);
    know('w9', 'known');
    rerender(page({ id: 'w9' }, { onBound }));
    await screen.findByText(/The server now shows none/);
    await waitFor(() => expect(onBound).toHaveBeenCalledTimes(2)); // an effect of what is shown
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(onBound).toHaveBeenCalledTimes(3);
    rerender(page({ id: 'w8', role: 'reader' }, { onBound })); // one that is as it was
    await screen.findByText(/A manager of this workspace must open it once/);
    rerender(page({ id: 'w9' }, { onBound }));
    await screen.findByText(/The server now shows none/);
    await waitFor(() => expect(onBound).toHaveBeenCalledTimes(4)); // an effect of what is shown
  });

  it('takes no choice while something else is under way', () => {
    const onReplace = vi.fn(), at = (busy: boolean) => <OtherVault now="none" name="Team" busy={busy} onCheck={() => {}} onReplace={onReplace} />;
    const { rerender } = render(at(false));
    fireEvent.click(screen.getByRole('button', { name: 'Start a new encrypted folder…' }));
    fireEvent.change(screen.getByLabelText(/Type the workspace name/), { target: { value: 'Team' } });
    rerender(at(true));
    const form = screen.getByRole('dialog').querySelector('form')!;
    fireEvent.submit(form);
    expect(onReplace).not.toHaveBeenCalled();
    rerender(at(false));
    fireEvent.submit(form);
    expect(onReplace).toHaveBeenCalledTimes(1);
  });

  // hold keeps the first answer whose URL matches, once when says so, until it is let go.
  function hold(url: RegExp, when = () => true) {
    let reached = () => {}, go = () => {}, done = false;
    const asked = new Promise<void>(r => { reached = r; }), held = new Promise<void>(r => { go = r; });
    vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => {
      if (!done && when() && url.test(String(i))) { done = true; reached(); await held; }
      return fake.fetch(i, o);
    });
    return { asked, go };
  }

  it('asks nothing under another workspace with the same vault before that one was checked itself', async () => {
    const { other } = await opened(); // never opened here, so it asks
    const { VaultSession } = await import('./client');
    const loads = vi.spyOn(VaultSession.prototype, 'loadTree');
    const { rerender } = render(page({ id: 'w3', vault: other }));
    const { asked, go } = hold(new RegExp(other), () => loads.mock.calls.length > 0); // while w3 is checked
    await unlock();
    await asked;
    rerender(page({ id: 'w4', name: 'Elsewhere', vault: other }));
    let checks = 0;
    const look = new MutationObserver(() => { if (!checks && screen.queryByRole('heading', { name: 'Nothing earlier to compare with' })) checks = loads.mock.calls.length; });
    look.observe(document.body, { childList: true, subtree: true });
    go();
    await waitFor(() => expect(checks).toBeGreaterThan(0));
    look.disconnect(); loads.mockRestore();
    expect(checks).toBe(2);
  });

  // The server shows another vault in w1, the manager takes it, and moves on before it opened.
  it('never offers under another workspace what is wrong with the one that was left', async () => {
    const { other } = await opened();
    const mine = await (async () => { const s = new VaultSession('u1', config, fake.bridge); await s.unlock(PASSPHRASE); const v = await s.createWorkspaceVault('w2'); s.lock(); return v; })();
    const { rerender } = render(page({ vault: other }));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    const loads = vi.spyOn(VaultSession.prototype, 'loadTree');
    const { asked, go } = hold(new RegExp(other), () => loads.mock.calls.length > 0); // while w1 is checked
    fake.outcomes.push({ code: 'rolled_back' });
    confirmBy('Use the folder the server shows', 'Team');
    await asked;
    rerender(page({ id: 'w2', name: 'Elsewhere', vault: mine }));
    const seen: string[] = [], look = new MutationObserver(() => seen.push(document.body.textContent ?? ''));
    look.observe(document.body, { childList: true, subtree: true, characterData: true });
    go();
    expect(await screen.findByRole('heading', { name: 'Nothing earlier to compare with' })).toBeTruthy();
    await new Promise(r => setTimeout(r, 50));
    look.disconnect(); loads.mockRestore();
    expect(fake.outcomes).toEqual([]);
    expect(seen.filter(t => /older than before|Manage/.test(t))).toEqual([]);
    expect(screen.queryByRole('button', { name: 'Manage' })).toBeNull();
  });

  it('asks nothing about discarding changes once another workspace is chosen', async () => {
    const { vault } = await opened();
    fake.outcomes.push({ code: 'rolled_back' });
    const { rerender } = render(page({ vault }));
    await unlock();
    let offer = (_: unknown) => {};
    const discard = vi.spyOn(VaultSession.prototype, 'discardOffer').mockImplementation(() => new Promise(r => { offer = r as typeof offer; }));
    fireEvent.click(await screen.findByRole('button', { name: 'Manage' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Discard newer changes…' }));
    await waitFor(() => expect(discard).toHaveBeenCalled());
    rerender(page({ id: 'w5', role: 'reader' }));
    offer({ restart: { from: { sequence: 1 }, lost: { sequence: 2 } }, notice: null, checkpoint: {} });
    await new Promise(r => setTimeout(r, 50));
    discard.mockRestore();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByText(/A manager of this workspace must open it once/)).toBeTruthy();
  });

  it('refuses instead of opening when another tab kept another vault before the person clicks Open', async () => {
    const { other } = await opened();
    render(page({ id: 'w3', vault: other }));
    await unlock();
    const open = await screen.findByRole('button', { name: 'Open' });
    know('w3', 'known');
    fireEvent.click(open);
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.queryByText('No files here yet')).toBeNull();
    expect(known('w3')).toBe('known');
  });

  it('refuses at a refresh after another tab kept another vault', async () => {
    const { vault, other } = await opened();
    render(page({ vault }));
    await unlock();
    await screen.findByText('No files here yet');
    know('w1', other);
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.queryByText('No files here yet')).toBeNull();
  });

  it('makes one more new vault when the manager chooses it again after the first is gone too', async () => {
    await opened();
    const create = vi.spyOn(VaultSession.prototype, 'createWorkspaceVault');
    const { rerender } = render(page({}));
    await unlock();
    for (const times of [1, 2]) {
      await screen.findByRole('heading', { name: TITLE });
      confirmBy('Start a new encrypted folder', 'Team');
      await waitFor(() => expect(create).toHaveBeenCalledTimes(times));
      await create.mock.results[times - 1].value;
      rerender(page({ id: 'w5', role: 'reader' })); // the server goes on showing none in w1
      await screen.findByText(/A manager of this workspace must open it once/);
      rerender(page({}));
    }
    create.mockRestore();
  });

  it('opens with Check again after another tab went back to what the server shows, and says why it could not ask', async () => {
    const { vault, other } = await opened();
    know('w1', other);
    let answer: () => Promise<void> = () => Promise.resolve();
    render(page({ vault }, { onBound: () => answer() }));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    answer = () => Promise.reject(new TypeError('Failed to fetch'));
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(await screen.findByText('Failed to fetch')).toBeTruthy();
    expect(screen.getByRole('heading', { name: TITLE })).toBeTruthy();
    answer = () => Promise.resolve();
    know('w1', vault); // the list says the same as before
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    expect(screen.queryByText('Failed to fetch')).toBeNull();
  });

  it('says so when the list could not be read after a new vault was made', async () => {
    const s = await session(); s.lock();
    render(page({}, { onBound: () => Promise.reject(new TypeError('Failed to fetch')) }));
    await unlock();
    expect(await screen.findByText('Failed to fetch')).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
  });

  it('says nothing about a workspace that was left meanwhile', async () => {
    const { vault, other } = await opened();
    localStorage.removeItem('kydrive-vault-workspace:u1:w1');
    const { rerender } = render(page({ vault }));
    const { asked, go } = hold(new RegExp(vault));
    await unlock();
    await asked;
    rerender(page({ id: 'w5', role: 'reader' }));
    know('w1', other); // another tab kept another one
    go();
    await new Promise(r => setTimeout(r, 50));
    expect(screen.getByText(/A manager of this workspace must open it once/)).toBeTruthy();
    expect(screen.queryByRole('heading', { name: TITLE })).toBeNull();
  });

  it('never shows the files under another workspace that the server gives the same vault', async () => {
    const { vault } = await opened();
    const { rerender } = render(page({ vault }));
    const { asked, go } = hold(new RegExp(vault));
    await unlock();
    await asked;
    const seen: string[] = [], look = new MutationObserver(() => seen.push(document.body.textContent ?? ''));
    rerender(page({ id: 'w2', name: 'Elsewhere', vault }));
    look.observe(document.body, { childList: true, subtree: true, characterData: true });
    go();
    expect(await screen.findByText(/knows this encrypted folder in another workspace/)).toBeTruthy();
    look.disconnect();
    expect(seen.length).toBeGreaterThan(0);
    expect(seen.filter(t => t.includes('No files here yet'))).toEqual([]);
  });

  it('stops an upload when another workspace that the server gives the same vault is chosen', async () => {
    const { vault } = await opened();
    const send = vi.spyOn(VaultSession.prototype, 'upload');
    const { rerender } = render(page({ vault }));
    await unlock();
    await screen.findByText('No files here yet');
    const { asked, go } = hold(/uploads/);
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['1'], 'one.txt'), new File(['2'], 'two.txt')] } });
    await asked;
    rerender(page({ id: 'w2', name: 'Elsewhere', vault }));
    go();
    expect(await screen.findByText(/knows this encrypted folder in another workspace/)).toBeTruthy();
    await Promise.allSettled(send.mock.results.map(r => r.value));
    await new Promise(r => setTimeout(r, 50));
    expect(send.mock.calls.length).toBe(1);
    send.mockRestore();
  });

  it.each(['reader', 'editor'])('gives a %s no way out, only whom to ask', async (role) => {
    const { other } = await opened();
    render(page({ vault: other, role, kind: 'shared' }));
    await unlock();
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.getByText(/Tell your administrator, or ask a manager of this workspace\. Don't add files here\./)).toBeTruthy();
    expect(screen.getAllByRole('button').map(b => b.textContent)).toEqual(expect.arrayContaining(['Check again']));
    expect(screen.queryByRole('button', { name: /…$/ })).toBeNull();
  });

  it('makes no new vault where the server shows none, until a manager says so', async () => {
    const { vault } = await opened();
    const create = vi.spyOn(VaultSession.prototype, 'createWorkspaceVault'), onBound = vi.fn();
    const { rerender } = render(page({}, { onBound }));
    await unlock();
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.getByText(/The server now shows none/)).toBeTruthy();
    expect(made()).toBe(0);
    onBound.mockClear();
    confirmBy('Start a new encrypted folder', 'Team');
    await waitFor(() => expect(onBound).toHaveBeenCalled());
    const next = await create.mock.results[0].value as string;
    create.mockRestore();
    expect(known('w1')).toBe(vault);
    rerender(page({ vault: next }, { onBound }));
    expect(await screen.findByRole('heading', { name: 'Your new encrypted workspace is ready' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    expect([known('w1'), given('w1')]).toEqual([next, [vault]]);
  });

  it('keeps the vault it knows when the server then refuses the new one because of readable files', async () => {
    const { vault } = await opened();
    fake.bindStatus = 409;
    const onPlaintext = vi.fn();
    render(page({}, { onPlaintext }));
    await unlock();
    await screen.findByRole('heading', { name: TITLE });
    confirmBy('Start a new encrypted folder', 'Team');
    await waitFor(() => expect(onPlaintext).toHaveBeenCalled());
    expect([known('w1'), given('w1')]).toEqual([vault, []]);
  });

  it('tells a member the same where the server shows none, without a request', async () => {
    know('w1', 'known');
    render(page({ role: 'editor', kind: 'shared' }));
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.queryByText(/must open it once/)).toBeNull();
    expect(screen.queryByRole('button', { name: /…$/ })).toBeNull();
    expect(fake.requests).toEqual([]);
  });

  it('knows nothing for another account in the same browser', async () => {
    know('w1', 'known', 'u2');
    render(page({ role: 'editor', kind: 'shared' }));
    expect(await screen.findByText(/A manager of this workspace must open it once/)).toBeTruthy();
  });

  it('asks the ordinary question after the browser\'s data was cleared', async () => {
    const { other } = await opened();
    localStorage.removeItem('kydrive-vault-workspace:u1:w1');
    render(page({ vault: other }));
    await unlock();
    expect(await screen.findByRole('heading', { name: 'Nothing earlier to compare with' })).toBeTruthy();
  });
});

describe('a workspace the server shows as not encrypted', () => {
  function server(vault: unknown, over: Partial<Workspace> = { items: 1 }) {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/vault/config') return vault instanceof Promise ? vault : Response.json(vault);
      if (url === '/api/drive/workspaces') return Response.json([ws(over)]);
      if (url.startsWith('/api/drive/workspaces/w1/files')) return Response.json([{ id: 'f1', name: 'Readable.txt', parent: '', revision: 1, size: 1, trashed: false }]);
      return Response.json(url === '/api/drive/personal-workspace' ? {} : []);
    }));
  }
  function Page({ hosted, user = 'u1', newTab = false }: { hosted: boolean; user?: string; newTab?: boolean }) {
    const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
    return <Drive admin={false} hosted={hosted} userId={user} workspaces={workspaces} onWorkspacesChange={setWorkspaces} selected="w1" onSelectWorkspace={() => {}} openInNewTab={newTab} />;
  }
  const refused = async () => {
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.getByText(/shows this workspace as not encrypted/)).toBeTruthy();
    expect(screen.getAllByRole('button').map(b => b.textContent)).toEqual(['Check again']);
    expect(screen.queryByText('Readable.txt')).toBeNull();
    expect(document.querySelector('input[type=file]')).toBeNull();
  };

  it.each([
    ['with files, self-hosted', false, config, { items: 1 }],
    ['with files, hosted', true, config, { items: 1 }],
    ['empty, with encryption off', false, { enabled: false }, { items: 0 }],
  ])('is refused without a way out: %s', async (_, hosted, vault, over) => {
    know('w1', 'known');
    server(vault, over);
    render(<Page hosted={hosted} />);
    await refused();
  });

  it('asks the server everything once more with Check again, and says when that failed', async () => {
    const { vault } = await opened();
    server({ enabled: false }, { items: 0 });
    render(<Page hosted={false} />);
    await refused();
    expect(screen.getByText(/somebody changed the server\. Tell your administrator\. Don't add files here\.$/)).toBeTruthy();
    vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch'); });
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(await screen.findByText('Failed to fetch')).toBeTruthy();
    expect(screen.getByRole('heading', { name: TITLE })).toBeTruthy();
    // The server shows the folder again and has encryption on again.
    const answers = async (i: RequestInfo | URL, o?: RequestInit) => {
      const url = String(i);
      if (url === '/api/vault/config') return Response.json(config);
      if (url === '/api/drive/workspaces') return Response.json([ws({ vault })]);
      return url.startsWith('/api/drive/') ? Response.json(url === '/api/drive/personal-workspace' ? {} : []) : fake.fetch(i, o);
    };
    vi.stubGlobal('fetch', answers);
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    await unlock();
    expect(await screen.findByText('No files here yet')).toBeTruthy();
  });

  it('opens it encrypted again with Check again after the server had claimed readable files', async () => {
    const { vault } = await opened();
    fake.bindStatus = 409;
    let shows: Partial<Workspace> = { items: 0 };
    vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => {
      const url = String(i);
      if (url === '/api/vault/config') return Response.json(config);
      if (url === '/api/drive/workspaces') return Response.json([ws(shows)]);
      return url.startsWith('/api/drive/') ? Response.json(url === '/api/drive/personal-workspace' ? {} : []) : fake.fetch(i, o);
    });
    render(<Page hosted={false} />);
    await unlock();
    await screen.findByText(/The server now shows none/);
    confirmBy('Start a new encrypted folder', 'Team');
    await refused();
    shows = { items: 0 };
    fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
    expect(await screen.findByText(/The server now shows none/)).toBeTruthy();
    expect(known('w1')).toBe(vault);
  });

  it('shows no readable view while the page still asks whether encryption is on', async () => {
    know('w1', 'known');
    let answer = (_: Response) => {};
    server(new Promise<Response>(r => { answer = r; }));
    render(<Page hosted={false} />);
    expect(await screen.findByText('Loading…')).toBeTruthy();
    expect(screen.queryByText('Readable.txt')).toBeNull();
    answer(Response.json(config));
    await refused();
  });

  it('takes no change in the readable view once another tab knows the workspace as encrypted', async () => {
    const tab = vi.spyOn(window, 'open');
    const begin: [string, () => void | Promise<void>][] = [
      ['a folder', async () => { fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' })); fireEvent.change(await screen.findByLabelText('Folder name'), { target: { value: 'New' } }); know('w1', 'known'); fireEvent.click(screen.getByRole('button', { name: 'Create' })); }],
      ['a document', async () => { fireEvent.click(await screen.findByRole('menuitem', { name: 'New whiteboard' })); await screen.findByLabelText('File name'); know('w1', 'known'); fireEvent.click(screen.getByRole('button', { name: 'Create & open' })); }],
      ['a file', () => { know('w1', 'known'); fireEvent.change(document.querySelector('input[type=file]')!, { target: { files: [new File(['x'], 'x.txt')] } }); }],
    ];
    for (const [what, act] of begin) {
      localStorage.clear();
      server(config);
      const { unmount } = render(<Page hosted={false} newTab />);
      await screen.findByText('Readable.txt');
      if (what !== 'a file') fireEvent.click(screen.getByRole('button', { name: 'New' }));
      await act();
      await refused();
      expect(vi.mocked(fetch).mock.calls.filter(([url, o]) => (o?.method ?? 'GET') !== 'GET' && url !== '/api/drive/personal-workspace'), what).toEqual([]);
      unmount();
    }
    expect(tab).not.toHaveBeenCalled();
    tab.mockRestore();
  });

  it('is not offered for moving a readable file from another one', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/vault/config') return Response.json({ enabled: false });
      if (url === '/api/drive/workspaces') return Response.json([ws({ items: 1 }), ws({ id: 'w2', name: 'Sealed', kind: 'shared' })]);
      if (url.startsWith('/api/drive/workspaces/w1/files')) return Response.json([{ id: 'f1', name: 'Readable.txt', parent: '', revision: 1, size: 1, trashed: false }]);
      return Response.json(url === '/api/drive/personal-workspace' ? {} : []);
    }));
    know('w2', 'known');
    render(<Page hosted={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Actions for Readable.txt' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Move' }));
    expect([...(await screen.findByLabelText('Workspace') as HTMLSelectElement).options].map(o => o.text)).toEqual(['Team']);
  });

  it('stays readable where this account never knew it as encrypted', async () => {
    know('w1', 'known', 'u2'); know('w2', 'known');
    server(config);
    render(<Page hosted={false} />);
    expect(await screen.findByText('Readable.txt')).toBeTruthy();
  });
});
