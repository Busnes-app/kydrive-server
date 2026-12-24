import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { FakeLocks, FakeVault } from './fake.test-support';
import { ClockWrong, heardDate, wrap } from './bridge';
import { profile } from '../brand';
import type { Workspace } from '../pages/drive/client';

// This device's clock against the servers' (docs/superpowers/specs/2026-12-11-native-vault-clients.md
// §4.3): a little off changes nothing, and further off is said as what it is, on open and on save.
let fake: FakeVault;
vi.mock('./bridge', async original => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { VaultRefused, VaultSession, fingerprint, resetVaultSession } = await import('./client');
const { EncryptedDrive } = await import('./EncryptedDrive');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const ws = (vault: string): Workspace => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, vault });
const PASSPHRASE = 'correct horse battery staple';
const S = 1_000, MIN = 60_000;
const approve = (body: Record<string, string>) => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json());
const approvals = () => fake.requests.filter(r => r.url === '/api/devices/approve').length;

beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch);
  const locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.unstubAllEnvs(); });

async function ready() {
  const s = new VaultSession('u1', config, fake.bridge);
  await s.link(approve);
  await s.createKey(PASSPHRASE);
  s.recoverySaved();
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  await s.loadTree();
  const folder = (Name: string) => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name }, vault);
  await folder('first');
  return { s, vault, folder };
}
// reopened is the same browser on a fresh page: nothing accepted yet.
async function reopened(vault: string) {
  fake.newPage();
  const s = new VaultSession('u1', config, fake.bridge);
  await s.unlock(PASSPHRASE);
  await s.open(vault);
  await s.loadTree();
  return s;
}

// clock is how far the servers are ahead: a slow computer sees dates ahead of its own.
it.each([['2 s slow', 2 * S], ['90 s slow', 90 * S], ['4 minutes fast', -4 * MIN]])('opens and saves with a clock %s', async (_, off) => {
  const { vault } = await ready();
  fake.clock = off;
  const s = await reopened(vault);
  await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'second' }, vault);
  await s.upload(vault, '', new File(['text'], 'a.txt'), 'a.txt', () => {});
  expect(s.list('').map(i => i.name).sort()).toEqual(['a.txt', 'first', 'second']);
});

it.each([['3 minutes slow', 3 * MIN], ['exactly 5 minutes fast', -5 * MIN], ['6 minutes fast', -6 * MIN], ['6 minutes slow', 6 * MIN]])('says that a clock %s is wrong, on open and on save', async (_, off) => {
  const { vault } = await ready();
  fake.clock = off;
  await expect(reopened(vault)).rejects.toBeInstanceOf(ClockWrong);
  fake.clock = 0;
  const s = await reopened(vault), entries = fake.feed.get(vault)!.length;
  fake.clock = off;
  const refused = off === -5 * MIN ? VaultRefused : ClockWrong; // see the next test
  await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'second' }, vault)).rejects.toBeInstanceOf(refused);
  await expect(s.upload(vault, '', new File(['text'], 'a.txt'), 'a.txt', () => {})).rejects.toBeInstanceOf(refused);
  expect(fake.feed.get(vault)).toHaveLength(entries);
  fake.clock = 0;
  await s.refresh();
  expect(s.list('').map(i => i.name)).toEqual(['first']);
});

// The same date means two things: on a fresh page it can only be the clock, and once this page
// accepted a newer one it is an old answer, which stays a refusal.
it('calls an old answer a refusal once this page accepted a newer one', async () => {
  const { s, vault } = await ready();
  fake.clock = -5 * MIN;
  const e = await s.refresh().catch((x: unknown) => x) as Error;
  expect(e).toBeInstanceOf(VaultRefused);
  expect(e.message).toContain('could not be checked');
  await expect(reopened(vault)).rejects.toBeInstanceOf(ClockWrong);
});

it('hears of the clock when only the account\'s record is refused for it', async () => {
  const { s } = await ready();
  fake.record = true;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault-seen-') ? Response.json({ error: 'device_clock' }, { status: 401 }) : fake.fetch(input, init));
  await expect(s.refresh()).rejects.toBeInstanceOf(ClockWrong);
  vi.stubGlobal('fetch', fake.fetch);
  await s.refresh();
  expect(s.list('').map(i => i.name)).toEqual(['first']);
});

it.each(['open', 'room for a new workspace', 'restore offer'])('passes on the device\'s own answer about the clock: %s', async step => {
  const { s } = await ready();
  fake.recordCode = fake.usageCode = 'clock';
  const heard = () => s.request('GET', '/api/vault-keys/u1'); // the server's date comes with any answer
  const ask = async () => { await heard(); return step === 'open' ? s.refresh() : step === 'restore offer' ? s.discardOffer() : s.createWorkspaceVault('w2'); };
  fake.clock = 90 * S;
  await expect(ask()).rejects.toBeInstanceOf(ClockWrong);
  fake.clock = 0; // the server's date agrees with this computer's: it is not the clock
  await expect(ask()).rejects.toBeInstanceOf(VaultRefused);
});

// The clock can also go wrong between the device's answer and the comparison that ends the check.
it('passes on the clock from the comparison at the end of a check', async () => {
  const { s } = await ready(), real = fake.bridge.call;
  fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'treeCheckFeed') throw new ClockWrong(); return real<T>(action, input); };
  await expect(s.refresh()).rejects.toBeInstanceOf(ClockWrong);
  expect(() => s.list('')).toThrow(); // nothing is listed until a check passes
  fake.bridge.call = real;
  await s.refresh();
  expect(s.list('').map(i => i.name)).toEqual(['first']);
});

// The server's Date header only chooses the words: what does not fit stays refused either way.
it.each([['agrees with this computer', () => new Date().toUTCString()], ['is missing', () => null], ['is no date', () => 'soon']])('keeps the strict words when the server\'s own date %s', async (_, date) => {
  const { s, vault } = await ready();
  for (const off of [3 * MIN, -5 * MIN]) {
    fake.clock = off; fake.date = date();
    const e = await s.refresh().catch((x: unknown) => x) as Error;
    expect(e).toBeInstanceOf(VaultRefused);
    expect(e.message).toContain('could not be checked');
    await expect(reopened(vault)).rejects.toThrow('did not verify');
    fake.clock = 0; fake.date = undefined;
    await s.open(vault); await s.loadTree();
  }
});

it('links no browser while its clock is off, however often it tries', async () => {
  const s = new VaultSession('u1', config, fake.bridge);
  const linked = vi.spyOn(fake.bridge, 'call');
  const links = () => linked.mock.calls.filter(([action]) => action === 'link').length;
  fake.clock = 6 * MIN;
  for (let i = 0; i < 3; i++) await expect(s.link(approve)).rejects.toBeInstanceOf(ClockWrong);
  expect(links()).toBe(0);
  fake.clock = 0;
  expect(await s.link(approve)).toBe('new');
  expect(links()).toBe(1);
});

it('knows the WebAssembly\'s answer about the clock from any other', () => {
  const answers = (raw: string) => () => wrap({ kyDriveVault: () => raw } as unknown as Parameters<typeof wrap>[0]).call('openVault');
  const clock = answers('{"value":null,"error":"vault checkpoint date does not fit this clock","clock":true}'), other = answers('{"value":null,"error":"The vault witness checkpoint did not verify"}');
  heardDate(new Date(Date.now() + 2 * MIN).toUTCString());
  expect(clock).toThrow(ClockWrong);
  expect(other).toThrow('did not verify');
  heardDate(new Date().toUTCString());
  expect(clock).toThrow('did not verify');
});

async function shown(vault: string) {
  fake.newPage(); resetVaultSession();
  render(<EncryptedDrive workspace={ws(vault)} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
  fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: PASSPHRASE } });
  fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
}
const WRONG = /Your computer's clock is wrong/;
const alert = () => screen.findByRole('alert', { name: 'Check your computer\'s clock' });
const again = async () => fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));

it('says what the clock shows, keeps the link and the keys, and opens with Try again once it is right', async () => {
  const { vault } = await ready();
  const keys = { ...localStorage }, linked = approvals();
  fake.clock = 6 * MIN;
  await shown(vault);
  const [, time, more] = (await alert()).textContent!.match(/Your computer's clock is wrong\. It shows (.+)\. Set the time and the time zone to automatic and try again\. (If .+\.)Try again$/)!;
  expect(Math.abs(Date.parse(time.replace(' at ', ' ')) - Date.now())).toBeLessThan(2 * MIN);
  expect(more).toBe(profile === 'krotri' ? 'If the time and the time zone shown are right, please contact Krotri support.' : 'If the time and the time zone shown are right, tell your administrator.');
  expect(document.body.textContent).not.toMatch(/did not verify|could not be checked|no longer recognises|changed/);
  // It asks again only when told to, and once each time.
  const before = fake.requests.length;
  await new Promise(r => setTimeout(r, 50));
  expect(fake.requests).toHaveLength(before);
  await again();
  await waitFor(() => expect(fake.requests).toHaveLength(before + 1));
  expect(await alert()).toBeTruthy();
  expect(screen.queryByRole('heading', { name: 'Link this browser again' })).toBeNull();
  expect({ ...localStorage }).toEqual(keys);
  fake.clock = 0;
  await again();
  expect(await screen.findByText('first')).toBeTruthy();
  expect(screen.queryByText(/clock/)).toBeNull();
  expect(approvals()).toBe(linked);
});

// Somebody five hours behind GMT set the time by hand while the computer's zone is Tokyo's: the time shown looks
// right, and only the zone tells what is wrong.
it('names the time zone, for a time set by hand in the wrong one', async () => {
  const { vault } = await ready(), H = 60 * MIN;
  vi.stubEnv('TZ', 'Asia/Tokyo');
  expect(new Date().getTimezoneOffset()).toBe(-540);
  fake.clock = 14 * H; // the real time is 14 hours later
  await shown(vault);
  const text = (await alert()).textContent!, time = text.match(/It shows (.+)\. Set the time and the time zone/)![1];
  expect(time).toMatch(/ GMT\+9$/);
  const read = Date.parse(time.replace(/ GMT\+9$/, ' GMT-5')); // as somebody five hours behind GMT reads it
  expect(Math.abs(read - Date.now() - fake.clock)).toBeLessThan(2 * MIN);
  expect(text).toContain('If the time and the time zone shown are right');
});

// A clock that goes wrong says nothing about the files, and what somebody was saving stays.
it.each([['3 minutes slow', 3 * MIN], ['6 minutes fast', -6 * MIN]])('keeps the files and the uploads when the clock goes wrong before a save: %s', async (_, off) => {
  const { vault } = await ready();
  await shown(vault);
  expect(await screen.findByText('first')).toBeTruthy();
  fake.clock = off;
  fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['one'], 'one.txt'), new File(['two'], 'two.txt')] } });
  expect(await alert()).toBeTruthy();
  expect(screen.getByText('first')).toBeTruthy();
  const rows = within(screen.getByRole('region', { name: 'Uploads' }));
  expect(rows.getAllByText(WRONG)).toHaveLength(2);
  expect(document.body.textContent).not.toMatch(/did not verify|could not be checked|no longer recognises|can't be listed/);
  // Still wrong: the same words, and nothing is lost.
  await again();
  await waitFor(() => expect((screen.getByRole('button', { name: 'Try again' }) as HTMLButtonElement).disabled).toBe(false));
  expect(rows.getAllByRole('button', { name: 'Retry' })).toHaveLength(2);
  fake.clock = 0;
  await again();
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull());
  for (const name of ['one.txt', 'two.txt']) {
    fireEvent.click(rows.getAllByRole('button', { name: 'Retry' })[0]);
    expect(await screen.findByRole('button', { name })).toBeTruthy();
  }
  expect(screen.queryByText(WRONG)).toBeNull();
  expect(approvals()).toBe(1);
});

it('goes on with a folder\'s upload that the clock stopped', async () => {
  const { vault } = await ready();
  await shown(vault);
  expect(await screen.findByText('first')).toBeTruthy();
  fake.clock = 3 * MIN;
  const inside = new File(['text'], 'inside.txt');
  Object.defineProperty(inside, 'webkitRelativePath', { value: 'Trip/inside.txt' });
  fireEvent.change(screen.getByLabelText('Choose folder to upload'), { target: { files: [inside] } });
  expect(await alert()).toBeTruthy();
  fake.clock = 0;
  await again();
  expect(await screen.findByRole('button', { name: 'Trip' })).toBeTruthy();
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  fireEvent.click(screen.getByRole('button', { name: 'Trip' }));
  expect(await screen.findByRole('button', { name: 'inside.txt' })).toBeTruthy();
});

it('keeps a new folder\'s name while the clock is wrong', async () => {
  const { vault } = await ready();
  await shown(vault);
  expect(await screen.findByText('first')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'New' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' }));
  const dialog = within(await screen.findByRole('dialog', { name: 'New folder' }));
  fireEvent.change(dialog.getByLabelText('Folder name'), { target: { value: 'Holiday' } });
  fake.clock = 3 * MIN;
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await dialog.findByText(WRONG)).toBeTruthy();
  expect((dialog.getByLabelText('Folder name') as HTMLInputElement).value).toBe('Holiday');
  fake.clock = 0;
  await waitFor(() => expect((dialog.getByRole('button', { name: 'Create' }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await screen.findByText('Holiday')).toBeTruthy();
  expect(screen.queryByRole('dialog', { name: 'New folder' })).toBeNull();
});
