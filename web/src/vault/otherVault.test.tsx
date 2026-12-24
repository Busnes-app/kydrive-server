import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { FakeLocks, FakeVault } from './fake.test-support';
import { OtherVaultShown, VaultSession, fingerprint, resetVaultSession } from './client';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');
const { Drive } = await import('../pages/Drive');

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
  const page = (over: Partial<Workspace>, on: { onBound?: () => void; onPlaintext?: () => void } = {}) =>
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

  it.each(['reader', 'editor'])('gives a %s no way out, only whom to ask', async (role) => {
    const { other } = await opened();
    render(page({ vault: other, role, kind: 'shared' }));
    await unlock();
    expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
    expect(screen.getByText(/Tell your administrator, or ask a manager of this workspace/)).toBeTruthy();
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
  function Page({ hosted, user = 'u1' }: { hosted: boolean; user?: string }) {
    const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
    return <Drive admin={false} hosted={hosted} userId={user} workspaces={workspaces} onWorkspacesChange={setWorkspaces} selected="w1" onSelectWorkspace={() => {}} openInNewTab={false} />;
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

  it('stays readable where this account never knew it as encrypted', async () => {
    know('w1', 'known', 'u2'); know('w2', 'known');
    server(config);
    render(<Page hosted={false} />);
    expect(await screen.findByText('Readable.txt')).toBeTruthy();
  });
});
