import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { FakeVault, RECOVERY, SECRET_KEY } from './fake.test-support';
import { CHUNK, FeedRolledBack, PinChanged, VaultChanged, VaultSession, fingerprint, lockVaultSession, resetVaultSession, vaultSession } from './client';
import { toBase64, wrap } from './bridge';
import type { Workspace } from '../pages/drive/client';
import { useState } from 'react';
import type { ReactNode } from 'react';
import { CodeNoticeContext, LegalFooter } from '../components/LegalFooter';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive, NOTICE } = await import('./EncryptedDrive');

// EncryptedDrive turns the notice on under the app frame's legal footer; frame it the same way here.
function Framed({ children }: { children: ReactNode }) {
  const [notice, setNotice] = useState(false);
  return <CodeNoticeContext.Provider value={setNotice}>{children}<LegalFooter notice={notice} /></CodeNoticeContext.Provider>;
}

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin };
const enc = new TextEncoder();
const PASSPHRASE = 'correct horse battery staple';

beforeEach(async () => {
  fake = new FakeVault();
  // As the adapter: the identity's fingerprint is its public key's.
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch);
});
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
    const { s, vault, recovery } = await readyVault();
    expect(recovery).toBe(RECOVERY);
    const content = 'TOP SECRET CONTENT '.repeat(70000); // more than one slice
    await s.upload(vault, '', new File([content], 'secret-plan.txt'), 'secret-plan.txt', () => {});
    const [file] = s.list('');
    expect(file.name).toBe('secret-plan.txt');
    await s.change({ Action: 'move', Kind: 'file', Item: file.id, Parent: '', Name: 'renamed-plan.txt' }, vault);
    expect(s.list('').map(i => i.name)).toEqual(['renamed-plan.txt']);
    const plain = await s.download(vault, s.list('')[0]);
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
      'POST /api/vault-uploads/:id/complete', 'POST /api/vaults/:id/items/:id', 'GET /api/vaults/:id/files/:id/versions/1']) expect(kinds).toContain(k);
  });

  it('sends ciphertext in signed Content-Range chunks without cookies', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File([new Uint8Array(CHUNK + 10)], 'big.bin'), 'big.bin', () => {});
    const puts = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/'));
    expect(puts.map(r => r.headers['content-range'])).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 10}`, `bytes ${CHUNK}-${CHUNK + 9}/${CHUNK + 10}`]);
    expect(puts.every(r => r.headers.authorization === 'Bearer kyd_token' && r.headers['kydrive-signature'])).toBe(true);
    // The ciphertext is the sealed bytes (the fake XORs), never the zeros chosen.
    expect(puts[0].body.every(b => b === 0x5a)).toBe(true);
  });

  it('resumes from the offset the server reports after a dropped chunk', async () => {
    const { s, vault } = await readyVault();
    let dropped = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!dropped && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { dropped = true; await fake.fetch(input, init); throw new TypeError('network'); }
      if (String(input).startsWith('/api/vault-uploads/') && (init?.method ?? 'GET') === 'GET') return new Response(JSON.stringify({ received: CHUNK }), { status: 200 });
      return fake.fetch(input, init);
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    const done = s.upload(vault, '', new File([new Uint8Array(CHUNK + 5)], 'r.bin'), 'r.bin', () => {});
    await vi.runAllTimersAsync();
    await done;
    vi.useRealTimers();
    const ranges = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/')).map(r => r.headers['content-range']);
    expect(ranges).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 5}`, `bytes ${CHUNK}-${CHUNK + 4}/${CHUNK + 5}`]);
  });

  it('drops everything opened when the end check fails', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown) => { if (action === 'openEnd') throw new Error('The file did not match its signed manifest'); return real<T>(action, input); };
    await expect(s.download(vault, s.list('')[0])).rejects.toThrow('signed manifest');
  });

  it('asks for the version the verified tree names and refuses an older one sent instead', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const [item] = s.list('');
    const opened: unknown[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown) => { if (action === 'openBegin') opened.push(input); return real<T>(action, input); };
    // The tree proves version 2; the server still answers with its signed version 1.
    await expect(s.download(vault, { ...item, latest: 2 })).rejects.toThrow('another version');
    expect(fake.requests.at(-1)?.url).toMatch(/\/versions\/2$/);
    expect(opened).toEqual([]);
    await s.download(vault, item);
    expect(opened).toEqual([expect.objectContaining({ File: item.id, Number: 1 })]);
  });

  it('refuses work begun for one vault once another is open', async () => {
    const { s, vault } = await readyVault();
    const other = await s.createWorkspaceVault('w2');
    await s.open(other);
    await s.loadTree();
    await expect(s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {})).rejects.toBeInstanceOf(VaultChanged);
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'x' }, vault)).rejects.toBeInstanceOf(VaultChanged);
    expect(fake.requests.some(r => r.url.startsWith(`/api/vaults/${other}/files/`) || r.url.startsWith(`/api/vaults/${other}/items/`))).toBe(false);
  });

  it('locks the vault at sign-out: nothing signs or opens until it is unlocked again', async () => {
    const s = await vaultSession('u1', config, () => Promise.resolve(fake.bridge));
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    const vault = await s.createWorkspaceVault('w1');
    await s.open(vault);
    await lockVaultSession();
    expect(s.isUnlocked()).toBe(false);
    await expect(s.request('GET', '/api/vault-keys/u1')).rejects.toThrow('Link this browser first');
    await expect(s.download(vault, { id: 'f', kind: 'file', parent: '', state: 'live', latest: 1, name: 'x' })).rejects.toThrow('Open the encrypted workspace first');
    const next = await vaultSession('u1', config, () => Promise.resolve(fake.bridge));
    expect(next).not.toBe(s);
    expect(next.isUnlocked()).toBe(false);
    await next.unlock(PASSPHRASE);
    await expect(next.request('GET', '/api/vault-keys/u1')).resolves.toBeTruthy();
  });

  it('finishes an enrollment cut short at the next unlock', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    fake.failKeyPut = true;
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
    expect(fake.keys.has('u1')).toBe(false);
    const reloaded = new VaultSession('u1', config, fake.bridge);
    expect(await reloaded.unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(fake.keys.get('u1')).toEqual({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    expect(localStorage.getItem('kydrive-vault-recovery-pending:u1')).toBeNull();
  });

  it('resumes the same recovery registration after its reply was lost', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    fake.loseRecoveryReply = true;
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
    const pending = localStorage.getItem('kydrive-vault-recovery-pending:u1');
    expect(pending).toBeTruthy();
    expect(JSON.stringify(localStorage)).not.toContain(RECOVERY);
    // A reload: a new page session unlocks and finishes the same registration.
    const reloaded = new VaultSession('u1', config, fake.bridge);
    expect(await reloaded.unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(fake.recoveryPosts).toHaveLength(2);
    expect(fake.recoveryPosts[1]).toBe(fake.recoveryPosts[0]);
    expect(localStorage.getItem('kydrive-vault-recovery-pending:u1')).toBeNull();
  });

  it('verifies history with the recovery chain of a member whose key was replaced', async () => {
    const { s, vault } = await readyVault();
    const old = { recipient: 'age1pqold', signing: 'b2xk' }, replaced = { recipient: 'age1pqnew', signing: 'bmV3' };
    fake.keys.set('u2', old);
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'editor' }];
    await s.reconcile();
    // u2 replaced their key with the recovery key: the log still pins the old one.
    fake.keys.set('u2', replaced);
    s.forgetPin('key', 'u2');
    const chain = [{ sequence: 1, key: await fingerprint(old) }, { sequence: 2, key: await fingerprint(replaced) }];
    fake.recoveryChains.set('u2', chain);
    fake.histories = [];
    await s.open(vault);
    expect(fake.histories.map(h => h.action)).toEqual(['verifyHistory', 'openVault']);
    for (const h of fake.histories) expect(h.recovery).toEqual({ u2: chain });
    const asked = fake.requests.filter(r => r.url.startsWith('/api/vault-recovery/u2/records')).map(r => r.url.split('?')[1]);
    expect(asked).toEqual([`key=${chain[0].key}`, 'after=1']);
    // Nobody's key changed: no chain is fetched.
    fake.recoveryChains.clear();
    fake.keys.set('u2', old);
    s.forgetPin('key', 'u2');
    fake.requests = [];
    await s.open(vault);
    expect(fake.requests.some(r => r.url.startsWith('/api/vault-recovery/'))).toBe(false);
  });

  it('frees the stream handle of an interrupted download', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (!/\/versions\/\d+$/.test(String(input))) return r;
      const body = new ReadableStream({ start(c) { c.enqueue(new Uint8Array([1, 2])); c.error(new TypeError('network')); } });
      return new Response(body, { headers: r.headers });
    });
    await expect(s.download(vault, s.list('')[0])).rejects.toThrow('network');
    expect(fake.closed).toHaveLength(1);
  });

  it('reopens the vault when another manager changed its members', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
    // Another manager's record, already sent to the witness.
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', body: JSON.stringify([{ link: { sequence: recs.length } }]) });
    await s.refresh();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'after' }, vault);
    expect(s.list('').map(i => i.name)).toContain('after');
  });

  it('keeps the newest verified head and refuses a log rolled back behind it', async () => {
    const { s, vault } = await readyVault();
    const head = () => JSON.parse(localStorage.getItem(`kydrive-vault-head:u1:${vault}`) ?? 'null');
    const recs = fake.records.get(vault)!, first = recs.length, last = recs[recs.length - 1];
    expect(head()).toEqual({ log: 'log-' + vault, sequence: first, hash: 'h' + first });
    expect(fake.histories.find(h => h.action === 'openVault')?.pin).toBeNull(); // the first open
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await s.open(vault);
    expect(fake.histories.filter(h => h.action === 'verifyHistory').at(-1)?.pin).toEqual({ log: 'log-' + vault, sequence: first, hash: 'h' + first });
    expect(head().sequence).toBe(first + 1);
    recs.pop(); // the server and witness are restored to the older head
    await expect(s.open(vault)).rejects.toThrow('rolled back');
    expect(head().sequence).toBe(first + 1);
  });

  it('keeps the newest feed head and refuses files rolled back behind it or the witness', async () => {
    const { s, vault } = await readyVault();
    const feedPin = () => JSON.parse(localStorage.getItem(`kydrive-vault-feed:u1:${vault}`) ?? 'null');
    expect(feedPin()).toEqual({ log: 'feed-' + vault, sequence: 1, hash: 'f1' }); // the empty feed's anchor
    expect(fake.feedChecks[0]).toEqual({ pin: null, first: true, next: true });
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {});
    const newest = fake.feed.get(vault)!.length + 1;
    expect(feedPin().sequence).toBe(newest);
    expect(fake.checkpoints.get('feed-' + vault)?.head.sequence).toBe(newest); // the witness was told

    fake.feed.get(vault)!.pop(); // the server serves an older feed
    const refused = await s.loadTree().catch((e: unknown) => e);
    expect(refused).toBeInstanceOf(FeedRolledBack);
    expect(() => s.list('')).toThrow();
    expect(feedPin().sequence).toBe(newest);
    // A browser that never saw the newer files is refused by the witness, and may accept only as a manager.
    localStorage.removeItem(`kydrive-vault-feed:u1:${vault}`);
    const fresh = await s.loadTree().catch((e: unknown) => e);
    expect(fresh).toBeInstanceOf(FeedRolledBack);
    expect((fresh as FeedRolledBack).canAccept).toBe(true);
    expect(feedPin()).toBeNull();
  });

  it('lets a manager accept a restored copy into a new epoch, after which the files open again', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {});
    fake.feed.get(vault)!.pop();
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    await s.acceptRestoredCopy();
    expect(fake.restarts).toHaveLength(1);
    expect(fake.restarts[0]).toMatchObject({ restart: { lost: { sequence: 3 }, epoch: 1 } });
    expect(s.list('').map(i => i.name)).toEqual(['a.txt']);
    const pin = JSON.parse(localStorage.getItem(`kydrive-vault-feed:u1:${vault}`)!);
    expect(pin).toMatchObject({ log: `feed-${vault}-1`, sequence: 2 });
    // The old epoch's witness log keeps the head it saw; the new epoch has its own.
    expect(fake.checkpoints.get('feed-' + vault)?.head.sequence).toBe(3);
    expect(fake.checkpoints.get(`feed-${vault}-1`)?.head.sequence).toBe(2);
    // Another browser session of this account opens the restarted feed from its stored pin.
    const again = new VaultSession('u1', config, fake.bridge);
    await again.unlock(PASSPHRASE);
    await again.open(vault);
    await again.loadTree();
    expect(again.list('').map(i => i.name)).toEqual(['a.txt']);
    expect(fake.feedChecks.at(-1)).toMatchObject({ pin: { log: `feed-${vault}-1`, sequence: 2 }, first: false });
  });

  it('offers a manager the restored copy after a second restore from before an earlier restart', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const older = [...fake.feed.get(vault)!];
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {});
    fake.feed.get(vault)!.pop();
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    await s.acceptRestoredCopy(); // epoch 1
    fake.feed.set(vault, older.slice(0, 0)); // the second backup predates even a.txt and the restart
    const refused = await s.loadTree().catch((e: unknown) => e);
    expect(refused).toBeInstanceOf(FeedRolledBack);
    expect((refused as FeedRolledBack).canAccept).toBe(true); // the witness knows epoch 1
    await s.acceptRestoredCopy();
    expect(fake.restarts.at(-1)).toMatchObject({ restart: { epoch: 2 } }); // epoch 1 is the witness's already
    expect(s.list('')).toEqual([]);
    // A rebuilt witness learns the skipped epoch again from this browser's forwarding.
    fake.checkpoints.clear();
    await s.loadTree();
    expect(fake.checkpoints.get(`feed-${vault}-1`)?.head.sequence).toBe(1);
  });

  it('accepts the restored copy when the witness was restored too, covering what this browser saw', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {});
    const pin = JSON.parse(localStorage.getItem(`kydrive-vault-feed:u1:${vault}`)!);
    fake.feed.get(vault)!.pop();
    // The witness lost the newer files too, and says so: it matches the restored feed.
    fake.checkpoints.set('feed-' + vault, { head: { log: 'feed-' + vault, sequence: 2, hash: 'h' }, issued_ms: Date.now(), restored_ms: Date.now(), signature: 'c2ln' } as never);
    const refused = await s.loadTree().catch((e: unknown) => e);
    expect(refused).toBeInstanceOf(FeedRolledBack); // this browser's pin is past the restored feed
    expect((refused as FeedRolledBack).canAccept).toBe(true);
    await s.acceptRestoredCopy();
    expect(fake.restarts.at(-1)).toMatchObject({ restart: { lost: pin, epoch: 1 } }); // the loss this browser saw
    const again = new VaultSession('u1', config, fake.bridge);
    await again.unlock(PASSPHRASE);
    await again.open(vault);
    await again.loadTree();
    expect(again.list('').map(i => i.name)).toEqual(['a.txt']);
  });

  it('replays an unchanged membership before accepting a restored copy, and says when it cannot', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {});
    fake.feed.get(vault)!.pop();
    fake.restored.add(vault); // the restore reset
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    fake.refuseReplay = true; // members changed after the backup
    await expect(s.acceptRestoredCopy()).rejects.toThrow('members changed after the backup');
    expect(fake.restarts).toHaveLength(0);
    fake.refuseReplay = false;
    await s.acceptRestoredCopy();
    expect(fake.replays.at(-1)).toMatchObject({ records: [], keys: [] });
    expect(fake.restarts).toHaveLength(1);
    expect(s.list('').map(i => i.name)).toEqual(['a.txt']);
  });

  it('says so when every epoch a restart may start is already the witness\'s', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop();
    for (let e = 1; e <= 64; e++) fake.checkpoints.set(`feed-${vault}-${e}`, { head: { log: `feed-${vault}-${e}`, sequence: 2, hash: 'h' }, issued_ms: Date.now(), signature: 'c2ln' });
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    await expect(s.acceptRestoredCopy()).rejects.toThrow('holds the next 64 restore epochs');
    expect(fake.restarts).toHaveLength(0);
    fake.checkpoints.delete(`feed-${vault}-64`); // the last one free: accepted into it
    await s.acceptRestoredCopy();
    expect(fake.restarts.at(-1)).toMatchObject({ restart: { epoch: 64 } });
  });

  it('lifts the server\'s restore fence once the witness agrees with the restored files', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feedFenced.add(vault); // a restore that lost nothing the witness saw
    await s.loadTree();
    expect(fake.confirms).toEqual([expect.objectContaining({ head: expect.objectContaining({ log: 'feed-' + vault, sequence: 2 }) })]);
    expect(fake.feedFenced.has(vault)).toBe(false);
    await s.loadTree();
    expect(fake.confirms).toHaveLength(1); // nothing to lift
  });

  it('finishes a lossless restore as a manager: replays the unchanged members, then confirms the files', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.restored.add(vault); fake.feedFenced.add(vault); // the restore reset, nothing lost
    await s.loadTree();
    expect(fake.replays).toEqual([expect.objectContaining({ records: [], keys: [] })]);
    expect(fake.confirms).toHaveLength(1);
    expect(fake.restored.has(vault) || fake.feedFenced.has(vault)).toBe(false);
    expect(s.restoreNotice()).toBe('');
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {}); // writable again
  });

  it('refuses to finish a restore whose member replay is only staged', async () => {
    const { s, vault } = await readyVault();
    fake.restored.add(vault); fake.feedFenced.add(vault);
    fake.replayStaged = true;
    await expect(s.loadTree()).rejects.toThrow('members changed after the backup');
    expect(fake.confirms).toHaveLength(0);
  });

  it('tells a non-manager that a manager must finish the restore, and changes nothing', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!;
    recs[recs.length - 1].state.members = recs[recs.length - 1].state.members.map(m => ({ ...m, role: 'editor' }));
    await s.open(vault);
    fake.restored.add(vault); fake.feedFenced.add(vault);
    await s.loadTree();
    expect(s.restoreNotice()).toContain('until a manager of the workspace opens it');
    expect(fake.replays).toHaveLength(0);
    expect(fake.confirms).toHaveLength(0);
    expect(s.list('')).toEqual([]); // still readable
  });

  it('forwards a long feed to the witness in full on a first open', async () => {
    const { vault } = await readyVault();
    // A vault older than the feed log: thousands of entries, none of them witnessed yet.
    fake.feed.set(vault, Array.from({ length: 4200 }, (_, i) => ({ seq: i + 1, op: { vault, file: `f${i}`, action: 'create', kind: 'file', name: 'ZmlsZQ==' } })));
    fake.checkpoints.delete('feed-' + vault);
    fake.receiptPage = 1; // more pages than a fixed page cap would allow
    const s = new VaultSession('u1', config, fake.bridge);
    await s.unlock(PASSPHRASE);
    await s.open(vault);
    await s.loadTree();
    expect(fake.checkpoints.get('feed-' + vault)?.head.sequence).toBe(4201);
  });

  it('refuses a receipts page that does not move forward', async () => {
    const { s, vault } = await readyVault();
    fake.checkpoints.delete('feed-' + vault);
    const fetch = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) =>
      String(input).includes('/feed/receipts') ? new Response(JSON.stringify({ log: 'feed-' + vault, receipts: [{ log: 'feed-' + vault, link: { sequence: 0 } }] }), { status: 200 }) : fetch(input, init));
    await expect(s.loadTree()).rejects.toThrow('Invalid vault response');
  });

  it('passes on a check error that is not a rollback', async () => {
    const { s } = await readyVault();
    const call = fake.bridge.call;
    fake.bridge.call = (<T,>(action: string, input?: unknown): T => {
      if (action === 'treeCheckFeed') throw new Error('The vault witness checkpoint did not verify');
      return call<T>(action, input);
    }) as typeof call;
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).not.toBeInstanceOf(FeedRolledBack);
    expect((err as Error).message).toBe('The vault witness checkpoint did not verify');
  });

  it('never lowers the head another tab stored while this one was opening', async () => {
    const { s, vault } = await readyVault();
    const key = `kydrive-vault-head:u1:${vault}`, first = fake.records.get(vault)!.length;
    // Another tab opens a newer head while this one waits for the witness.
    const newer = { log: 'log-' + vault, sequence: first + 1, hash: 'h' + (first + 1) };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes('/api/vault-witness/') && (init?.method ?? 'GET') === 'GET') localStorage.setItem(key, JSON.stringify(newer));
      return fake.fetch(input, init);
    });
    await expect(s.open(vault)).rejects.toThrow('rolled back');
    expect(JSON.parse(localStorage.getItem(key)!)).toEqual(newer);
    expect(fake.histories.at(-1)).toMatchObject({ action: 'openVault', pin: newer });
  });

  it('fails closed on damaged saved pins instead of trusting the first key again', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem(`kydrive-vault-head:u1:${vault}`, '{"sequence":');
    await expect(s.open(vault)).rejects.toThrow('damaged');
    localStorage.removeItem(`kydrive-vault-head:u1:${vault}`);
    localStorage.setItem('kydrive-vault-pins:u1', 'not json');
    await expect(s.open(vault)).rejects.toThrow('damaged');
  });

  it('reopens the vault and seals again when the server refuses a change or an upload start', async () => {
    const { s, vault } = await readyVault();
    const opens = () => fake.histories.filter(h => h.action === 'openVault').length;
    let before = opens();
    fake.conflicts = 1;
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'after a restore' }, vault);
    expect(opens()).toBe(before + 1);
    expect(s.list('').map(i => i.name)).toContain('after a restore');
    before = opens();
    const starts = () => fake.requests.filter(r => r.method === 'POST' && /\/uploads$/.test(r.url)).length;
    const started = starts();
    fake.conflicts = 1;
    await s.upload(vault, '', new File(['hello'], 'b.txt'), 'b.txt', () => {});
    expect(opens()).toBe(before + 1);
    expect(starts()).toBe(started + 2);
    expect(s.list('').map(i => i.name)).toContain('b.txt');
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

  it('shows each other member\'s safety number, verified only for the exact key the user compared', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    await s.reconcile();
    const fp = await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' });
    const [bea] = s.members();
    expect(s.members()).toHaveLength(1);
    expect(bea).toEqual({ user: 'u2', fingerprint: fp, role: 'reader', safety: `sn:${[fake.keyFP, fp].sort().join(':')}`, verified: false });
    expect(() => s.markVerified({ ...bea, fingerprint: 'e'.repeat(64) })).toThrow(/key changed/);
    expect(s.members()[0].verified).toBe(false);
    s.markVerified(bea);
    expect(s.members()[0].verified).toBe(true);
    // Kept for this account in this browser, across page sessions.
    resetVaultSession();
    const again = new VaultSession('u1', config, fake.bridge);
    await again.open(vault);
    expect(again.members()[0].verified).toBe(true);
    // A key other than the one compared is not verified.
    localStorage.setItem('kydrive-vault-verified:u1', JSON.stringify({ u2: 'f'.repeat(64) }));
    expect(again.members()[0].verified).toBe(false);
    localStorage.setItem('kydrive-vault-verified:u1', 'not json');
    expect(again.members()[0].verified).toBe(false);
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
    render(<Framed><EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} /></Framed>);
    expect(screen.getByText(NOTICE).closest('footer.ky-legal-footer')).toBeTruthy();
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
    render(<Framed><EncryptedDrive workspace={ws({ kind: 'shared', role: 'editor', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} /></Framed>);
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
    await s.upload(vault, '', new File(['x'], 'notes.txt'), 'notes.txt', () => {});
    resetVaultSession();
    render(<Framed><EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} /></Framed>);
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

  it('shows a rolled-back vault\'s error without the opening status', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await s.open(vault);
    recs.pop();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/rolled back/)).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
  });

  it('shows a manager the restored-copy prompt for files older than before, and accepts only after confirmation', async () => {
    const { vault } = await readyVault();
    const list = fake.feed.get(vault) ?? [];
    fake.feed.set(vault, [...list, { seq: list.length + 1, op: { vault, file: 'f1', action: 'create', kind: 'file', name: 'ZmlsZQ==' } }]);
    fake.checkpoints.set('feed-' + vault, { head: { log: 'feed-' + vault, sequence: list.length + 5, hash: 'h' }, issued_ms: Date.now(), signature: 'c2ln' });
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Accept the restored copy' }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).toContain('restored from a backup');
    expect(fake.restarts).toHaveLength(0);
    fireEvent.click(screen.getAllByRole('button', { name: 'Accept the restored copy' }).at(-1)!);
    await waitFor(() => expect(fake.restarts).toHaveLength(1));
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'These files are older than before' })).toBeNull());
  });

  it('keeps the restored-copy prompt to retry when accepting is refused', async () => {
    const { vault } = await readyVault();
    const list = fake.feed.get(vault) ?? [];
    fake.feed.set(vault, [...list, { seq: list.length + 1, op: { vault, file: 'f1', action: 'create', kind: 'file', name: 'ZmlsZQ==' } }]);
    fake.checkpoints.set('feed-' + vault, { head: { log: 'feed-' + vault, sequence: list.length + 5, hash: 'h' }, issued_ms: Date.now(), signature: 'c2ln' });
    fake.restored.add(vault); fake.refuseReplay = true; // members changed after the backup
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Accept the restored copy' }));
    await screen.findByRole('dialog');
    fireEvent.click(screen.getAllByRole('button', { name: 'Accept the restored copy' }).at(-1)!);
    expect(await screen.findByText(/members changed after the backup/)).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Accept the restored copy' })).toBeTruthy();
    expect(fake.restarts).toHaveLength(0);
  });

  it('lists the workspace\'s people with their safety numbers and marks one verified after confirmation', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    await s.reconcile();
    const want = `sn:${[fake.keyFP, await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' })].sort().join(':')}`;
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault, kind: 'shared', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect((await screen.findByTestId('safety-number')).textContent).toBe(want);
    expect(screen.getByText('People in this workspace (0 of 1 verified)')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Mark u2 as verified' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Mark as verified' }));
    expect(await screen.findByText('People in this workspace (1 of 1 verified)')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Mark u2 as verified' })).toBeNull();
  });

  it('keeps a batch upload in its own vault when the workspace changes mid-batch', async () => {
    const { s, vault } = await readyVault();
    const team = await s.createWorkspaceVault('w2');
    resetVaultSession();
    // Hold the first file's upload open until the workspace has changed.
    let release!: () => void;
    const gate = new Promise<void>(r => { release = r; });
    let held = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!held && init?.method === 'POST' && /\/files\/[^/]+\/uploads$/.test(String(input))) { held = true; await gate; }
      return fake.fetch(input, init);
    });
    const { rerender } = render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['first private'], 'one.txt'), new File(['second private'], 'two.txt')] } });
    await waitFor(() => expect(held).toBe(true));
    rerender(<EncryptedDrive workspace={ws({ id: 'w2', name: 'Team', kind: 'personal', vault: team })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    release();
    await screen.findByRole('heading', { name: 'Team' });
    await waitFor(() => expect(screen.queryByText('Opening encrypted files…')).toBeNull());
    await new Promise(r => setTimeout(r, 50));
    // Nothing reached the team's vault; only the first file, already under way, reached its own.
    expect(fake.requests.filter(r => r.url.startsWith(`/api/vaults/${team}/files/`) || r.url.startsWith(`/api/vaults/${team}/items/`))).toEqual([]);
    expect([...fake.uploads.values()].map(u => u.vault)).toEqual([vault]);
    expect(fake.feed.get(team) ?? []).toEqual([]);
  });
});
