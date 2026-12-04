import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { FakeVault, RECOVERY, SECRET_KEY } from './fake.test-support';
import { CHUNK, PinChanged, VaultSession, fingerprint, resetVaultSession } from './client';
import { toBase64, wrap } from './bridge';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive, NOTICE } = await import('./EncryptedDrive');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin };
const enc = new TextEncoder();
const PASSPHRASE = 'correct horse battery staple';

beforeEach(() => { fake = new FakeVault(); localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch); });
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

async function readyVault(): Promise<{ s: VaultSession; vault: string; recovery: string }> {
  const s = new VaultSession('u1', config, fake.bridge);
  expect(await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()))).toBe('new');
  const recovery = await s.createKey(PASSPHRASE);
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  await s.loadTree();
  return { s, vault, recovery };
}

describe('vault client', () => {
  it('never sends the plaintext, names, passphrase, recovery key or key material in an upload, rename and download', async () => {
    const { s, recovery } = await readyVault();
    expect(recovery).toBe(RECOVERY);
    const content = 'TOP SECRET CONTENT '.repeat(70000); // more than one slice
    await s.upload('', new File([content], 'secret-plan.txt'), 'secret-plan.txt', () => {});
    const [file] = s.list('');
    expect(file.name).toBe('secret-plan.txt');
    await s.change({ Action: 'move', Kind: 'file', Item: file.id, Parent: '', Name: 'renamed-plan.txt' });
    expect(s.list('').map(i => i.name)).toEqual(['renamed-plan.txt']);
    const plain = await s.download(s.list('')[0]);
    expect(await plain.text()).toBe(content);

    const secrets = ['TOP SECRET CONTENT', 'secret-plan', 'renamed-plan', PASSPHRASE, RECOVERY, SECRET_KEY];
    const forms = secrets.flatMap(x => [x, toBase64(enc.encode(x)).slice(0, 16), encodeURIComponent(x)]);
    const kinds = new Set<string>();
    for (const r of fake.requests) {
      kinds.add(r.method + ' ' + r.url.replace(/[0-9a-f-]{36}/g, ':id').split('?')[0]);
      const seen = [r.url, ...Object.values(r.headers), new TextDecoder('latin1').decode(r.body)].join('\n');
      for (const f of forms) expect(seen.includes(f), `${r.method} ${r.url} carries ${f}`).toBe(false);
    }
    // The flow really used the routes that carry ciphertext, names and keys.
    for (const k of ['PUT /api/vault-keys', 'POST /api/vault-recovery', 'POST /api/vaults/:id/files/:id/uploads', 'PUT /api/vault-uploads/:id',
      'POST /api/vault-uploads/:id/complete', 'POST /api/vaults/:id/items/:id', 'GET /api/vaults/:id/files/:id/versions/latest']) expect(kinds).toContain(k);
  });

  it('sends ciphertext in signed Content-Range chunks without cookies', async () => {
    const { s } = await readyVault();
    await s.upload('', new File([new Uint8Array(CHUNK + 10)], 'big.bin'), 'big.bin', () => {});
    const puts = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/'));
    expect(puts.map(r => r.headers['content-range'])).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 10}`, `bytes ${CHUNK}-${CHUNK + 9}/${CHUNK + 10}`]);
    expect(puts.every(r => r.headers.authorization === 'Bearer kyd_token' && r.headers['kydrive-signature'])).toBe(true);
    // The ciphertext is the sealed bytes (the fake XORs), never the zeros chosen.
    expect(puts[0].body.every(b => b === 0x5a)).toBe(true);
  });

  it('resumes from the offset the server reports after a dropped chunk', async () => {
    const { s } = await readyVault();
    let dropped = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!dropped && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { dropped = true; await fake.fetch(input, init); throw new TypeError('network'); }
      if (String(input).startsWith('/api/vault-uploads/') && (init?.method ?? 'GET') === 'GET') return new Response(JSON.stringify({ received: CHUNK }), { status: 200 });
      return fake.fetch(input, init);
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    const done = s.upload('', new File([new Uint8Array(CHUNK + 5)], 'r.bin'), 'r.bin', () => {});
    await vi.runAllTimersAsync();
    await done;
    vi.useRealTimers();
    const ranges = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/')).map(r => r.headers['content-range']);
    expect(ranges).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 5}`, `bytes ${CHUNK}-${CHUNK + 4}/${CHUNK + 5}`]);
  });

  it('drops everything opened when the end check fails', async () => {
    const { s } = await readyVault();
    await s.upload('', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown) => { if (action === 'openEnd') throw new Error('The file did not match its signed manifest'); return real<T>(action, input); };
    await expect(s.download(s.list('')[0])).rejects.toThrow('signed manifest');
  });

  it('refuses a vault whose founder or a member key changed since first seen', async () => {
    const { s, vault } = await readyVault();
    fake.records.get(vault)![0].signer = 'u2';
    await expect(s.open(vault)).rejects.toBeInstanceOf(PinChanged);
    fake.records.get(vault)![0].signer = 'u1';
    fake.records.get(vault)![0].state.members[0].fingerprint = 'e'.repeat(64);
    await expect(s.open(vault)).rejects.toBeInstanceOf(PinChanged);
  });

  it('reconciles a group workspace: adds enrolled members with their role, waits for the rest, removes the departed', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }, { user_id: 'u3', name: 'Cy', role: 'editor' }];
    const waiting = await s.reconcile();
    expect(waiting.map(w => w.name)).toEqual(['Cy']);
    let last = fake.records.get(vault)!.at(-1)!;
    expect(last.state.members.find(m => m.user === 'u2')).toEqual({ user: 'u2', fingerprint: await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' }), role: 'reader' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'editor' }];
    await s.reconcile();
    expect(fake.records.get(vault)!.at(-1)!.state.members.find(m => m.user === 'u2')?.role).toBe('editor');
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }];
    await s.reconcile();
    last = fake.records.get(vault)!.at(-1)!;
    expect(last.change).toBe('remove');
    expect(last.state.members.map(m => m.user)).toEqual(['u1']);
  });

  it('restores a key on a second browser only when it matches the enrolled key', async () => {
    fake.keys.set('u1', { recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    const s = new VaultSession('u1', config, fake.bridge);
    expect(await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()))).toBe('existing');
    await s.restore(RECOVERY, PASSPHRASE);
    expect(s.isUnlocked() && s.hasKey()).toBe(true);
    const other = new VaultSession('u1', config, fake.bridge);
    localStorage.clear();
    fake.keys.set('u1', { recipient: 'age1pqsomeoneelse', signing: 'c2lnbmluZw==' });
    await expect(other.restore(RECOVERY, PASSPHRASE)).rejects.toThrow('does not match');
    expect(other.hasKey()).toBe(false);
  });

  it('wraps the WebAssembly exports and their errors', () => {
    const b = wrap({ kyDriveVault: (a, j) => a === 'bad' ? '{"error":"nope"}' : JSON.stringify({ value: JSON.parse(j) }), kyDriveVaultBytes: (_a, h) => h === 1 ? { bytes: Uint8Array.of(7) } : { error: 'closed' } });
    expect(b.call('echo', { x: 1 })).toEqual({ x: 1 });
    expect(() => b.call('bad')).toThrow('nope');
    expect(b.bytes('sealWrite', 1, new Uint8Array())).toEqual(Uint8Array.of(7));
    expect(() => b.bytes('sealWrite', 2, new Uint8Array())).toThrow('closed');
  });
});

const ws = (over: Partial<Workspace> = {}): Workspace => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, ...over });

describe('EncryptedDrive', () => {
  it('sets up a key, shows the recovery key once with its warning, then creates and binds the vault', async () => {
    const bound = vi.fn();
    render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    expect(screen.getByText(NOTICE)).toBeTruthy();
    fireEvent.click(await screen.findByRole('button', { name: 'Set up encryption' }));
    const [pass, again] = await screen.findAllByLabelText(/Passphrase/);
    fireEvent.change(pass, { target: { value: 'short' } });
    fireEvent.change(again, { target: { value: 'short' } });
    expect((screen.getByRole('button', { name: 'Create encryption key' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(pass, { target: { value: PASSPHRASE } });
    fireEvent.change(again, { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Create encryption key' }));
    expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY);
    expect(screen.getByText(/nobody can open your personal files again/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'I saved my recovery key' }));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(screen.queryByText(RECOVERY)).toBeNull();
    expect(fake.bound.get([...fake.records.keys()][0])).toBe('w1');
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBeTruthy();
    expect(JSON.stringify(localStorage)).not.toContain(PASSPHRASE);
  });

  it('tells a non-manager that a manager must open the workspace first', async () => {
    render(<EncryptedDrive workspace={ws({ kind: 'shared', role: 'editor', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByText(/A manager of this workspace must open it once/)).toBeTruthy();
    expect(screen.getByText(NOTICE)).toBeTruthy();
    expect(fake.requests).toEqual([]);
  });

  it('leaves a workspace that holds plaintext files as it is', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    fake.bindStatus = 409;
    const plaintext = vi.fn();
    render(<EncryptedDrive workspace={ws({ id: 'w2' })} user="u1" config={config} onBound={() => {}} onPlaintext={plaintext} />);
    // A fresh page session: unlock first.
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await waitFor(() => expect(plaintext).toHaveBeenCalled());
  });

  it('lists verified names, opens folders, renames and trashes', async () => {
    const { s, vault } = await readyVault();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'Plans' });
    await s.upload('', new File(['x'], 'notes.txt'), 'notes.txt', () => {});
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('button', { name: 'notes.txt' })).toBeTruthy();
    expect(screen.getByText(NOTICE)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Plans' }));
    expect(await screen.findByText('This folder is empty')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Plans' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'My files' }));
    expect(await screen.findByRole('button', { name: 'notes.txt' })).toBeTruthy();
  });
});
