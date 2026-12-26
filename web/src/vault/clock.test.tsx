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
const { AckRequired, AGAIN, FeedRolledBack, SeenRefused, SignInAgain, VaultRefused, VaultSession, fingerprint, resetVaultSession } = await import('./client');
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

// answering has the server answer the requests that match, n of them, with this instead.
function answering(match: (url: string, method: string) => boolean, status = 401, error = 'device_clock', n = Infinity) {
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => n > 0 && match(String(input), init?.method ?? 'GET') ? (n--, Response.json({ error }, { status })) : fake.fetch(input, init));
}
const right = () => { fake.clock = 0; vi.stubGlobal('fetch', fake.fetch); };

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

// What the device refuses for another reason stays that refusal while the clock is off too.
it.each([
  ['rolled_back', FeedRolledBack], ['behind', FeedRolledBack], ['forked', VaultRefused], ['cancelled_saved', VaultRefused], ['seen_refused', SeenRefused], ['ack_required', AckRequired],
  ['unrecorded', ClockWrong], ['clock', ClockWrong],
] as const)('puts no refusal of the device behind the clock: %s', async (code, kind) => {
  const { s, vault } = await ready();
  fake.record = true;
  const ask = async () => { answering(url => url.startsWith('/api/vault-seen-')); return s.refresh().catch((x: unknown) => x); };
  fake.recordCode = code;
  expect(await ask()).toBeInstanceOf(kind);
  expect(s.isChecked(vault)).toBe(false);
  if (kind !== ClockWrong) {
    await expect(s.discardOffer()).rejects.toThrow('can\'t discard'); // the device refused to sign it
  } else await expect(s.discardOffer()).rejects.toBeInstanceOf(ClockWrong);
});

// The same for what ends the device's run: a refused request, or an error of the page itself.
it.each([
  ['this browser was removed', 'device_revoked', () => answers('device_revoked')],
  ['a wipe waits', 'device_wipe_pending', () => answers('device_wipe_pending')],
  ['the page stopped', 'the page stopped', (vault: string) => { localStorage.removeItem(`kydrive-vault-feed:u1:${vault}`); fake.crashAfterFloor = true; answers(); }],
  ['the workspace was closed', 'could not be checked', (_: string, close: () => void) => answers('', close)],
])('puts no error that ended the check behind the clock: %s', async (_, message, begin) => {
  const { s, vault } = await ready();
  fake.record = true;
  begin(vault, () => s.close());
  await expect(s.sync()).rejects.toThrow(message);
});
// answers has the account's record refused for the clock, and the feed for error if there is one.
function answers(error = '', meanwhile = () => {}) {
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.startsWith('/api/vault-seen-')) { meanwhile(); return Response.json({ error: 'device_clock' }, { status: 401 }); }
    return error && /\/feed(\?|$)/.test(url) ? Response.json({ error }, { status: 401 }) : fake.fetch(input, init);
  });
}
// An answer that did not come says nothing else, so it is the clock.
it('says the clock when the rest of the check got no answer', async () => {
  const { s } = await ready();
  fake.record = true;
  answering(url => url.startsWith('/api/vault-seen-'));
  const clock = globalThis.fetch;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => /\/feed(\?|$)/.test(String(input)) ? Response.json({ error: 'busy' }, { status: 503 }) : clock(input, init));
  await expect(s.sync()).rejects.toBeInstanceOf(ClockWrong);
});

it('asks to sign in again before it says the clock', async () => {
  const { s } = await ready();
  fake.record = true; fake.recordCode = 'unrecorded';
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    return url.startsWith('/api/vault-seen-') ? Response.json({ error: 'Your sign-in ended', code: 'sign_in_again' }, { status: 403 })
      : /\/feed(\?|$)/.test(url) ? Response.json({ error: 'device_clock' }, { status: 401 }) : fake.fetch(input, init);
  });
  await expect(s.sync()).rejects.toBeInstanceOf(SignInAgain);
});

it('finishes a setup once when it is asked twice at the same moment', async () => {
  const s = new VaultSession('u1', config, fake.bridge);
  await s.link(approve);
  answering(url => url === '/api/vault-recovery');
  await expect(s.createKey(PASSPHRASE)).rejects.toBeInstanceOf(ClockWrong);
  right();
  const [one, two] = await Promise.all([s.finish(), s.finish()]);
  expect(one).toBeTruthy();
  expect(two).toBe(one);
  expect(fake.requests.filter(r => r.method === 'POST' && r.url === '/api/vault-recovery')).toHaveLength(1);
});

it('links once, although the clock stopped what came after it', async () => {
  const s = new VaultSession('u1', config, fake.bridge);
  answering(url => url.startsWith('/api/vault-keys/'));
  await expect(s.link(approve)).rejects.toBeInstanceOf(ClockWrong);
  right();
  expect(await s.link(approve)).toBe('new');
  expect(approvals()).toBe(1);
  await s.createKey(PASSPHRASE);
  s.lock();
  await s.link(approve); // another one, once that was used
  expect(approvals()).toBe(2);
});

it('says that no other workspace fits, also with a clock that is off', async () => {
  const { s } = await ready();
  fake.record = true; fake.usageCode = 'too_many_vaults';
  answering(url => url.startsWith('/api/vault-seen-'));
  await expect(s.createWorkspaceVault('w2')).rejects.toThrow('limit');
  fake.usageCode = 'unrecorded';
  await expect(s.createWorkspaceVault('w2')).rejects.toBeInstanceOf(ClockWrong);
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

// The server's Date header opens nothing: what does not fit is refused either way.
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
  expect(more).toBe(profile === 'krotri' ? 'If the time and the time zone shown are right, contact Krotri support.' : 'If the time and the time zone shown are right, tell your administrator.');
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

// open shows the workspace with its files.
async function opened() {
  const { vault } = await ready();
  await shown(vault);
  expect(await screen.findByText('first')).toBeTruthy();
  return vault;
}
const free = () => waitFor(() => expect((screen.getByRole('button', { name: 'Refresh' }) as HTMLButtonElement).disabled).toBe(false));
const choose = (...names: string[]) => fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: names.map(n => new File([n], n)) } });
const chooseFolder = () => {
  const inside = new File(['text'], 'inside.txt');
  Object.defineProperty(inside, 'webkitRelativePath', { value: 'Trip/inside.txt' });
  fireEvent.change(screen.getByLabelText('Choose folder to upload'), { target: { files: [inside] } });
};
const rows = () => within(screen.getByRole('region', { name: 'Uploads' }));

it('goes on with a folder\'s upload that the clock stopped, however often it was still wrong', async () => {
  await opened();
  fake.clock = 3 * MIN;
  chooseFolder();
  expect(await alert()).toBeTruthy();
  for (let i = 0; i < 2; i++) { await free(); await again(); await free(); expect(await alert()).toBeTruthy(); }
  fake.clock = 0;
  await again();
  expect(await screen.findByRole('button', { name: 'Trip' })).toBeTruthy();
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  fireEvent.click(screen.getByRole('button', { name: 'Trip' }));
  expect(await screen.findByRole('button', { name: 'inside.txt' })).toBeTruthy();
  expect(rows().getAllByRole('listitem')).toHaveLength(1); // once
});

// The alert stands and nothing is checked: what somebody chooses now waits too, in its order.
it('keeps uploads chosen while the clock is wrong, and does them once it is right', async () => {
  await opened();
  fake.clock = 3 * MIN;
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await alert()).toBeTruthy();
  await free();
  chooseFolder();
  await free();
  choose('late.txt');
  await free();
  expect(await alert()).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/can't be listed|Open the encrypted workspace first/);
  fake.clock = 0;
  await again();
  await waitFor(() => expect(screen.getByText('2 files uploaded')).toBeTruthy());
  expect(rows().getAllByRole('listitem').map(r => r.querySelector('span')!.textContent)).toEqual(['inside.txt', 'late.txt']);
  expect(await screen.findByRole('button', { name: 'late.txt' })).toBeTruthy();
  expect(screen.queryByText(WRONG)).toBeNull();
});

// Uploads the clock stopped belong to the workspace they were chosen for: after a switch nothing of
// them reaches the other one.
async function two() {
  const { s, vault } = await ready(), team = await s.createWorkspaceVault('w2');
  const page = (w: Workspace) => <EncryptedDrive workspace={w} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />;
  fake.newPage(); resetVaultSession();
  const { rerender } = render(page(ws(vault)));
  fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: PASSPHRASE } });
  fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
  expect(await screen.findByText('first')).toBeTruthy();
  // hold keeps the first write to the first workspace waiting, and then answers it with this, if given.
  const hold = (answer?: () => Response) => {
    let release!: () => void, held = false;
    const gate = new Promise<void>(r => { release = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!held && init?.method === 'POST' && String(input).startsWith(`/api/vaults/${vault}/`)) { held = true; await gate; if (answer) return answer(); }
      return fake.fetch(input, init);
    });
    return { release, held: () => waitFor(() => expect(held).toBe(true)) };
  };
  const leave = () => rerender(page({ ...ws(team), id: 'w2', name: 'Team' })), back = () => rerender(page(ws(vault)));
  // untouched waits until the second workspace is open and idle.
  const untouched = async () => {
    expect(await screen.findByRole('heading', { name: 'Team' })).toBeTruthy();
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    await free();
    await new Promise(r => setTimeout(r, 50));
    await free();
    expect(fake.requests.filter(r => new RegExp(`^/api/vaults/${team}/(files|items)`).test(r.url))).toEqual([]);
    expect(fake.feed.get(team) ?? []).toEqual([]);
    expect(screen.queryByText(/Trip|inside\.txt|late\.txt/)).toBeNull();
  };
  return { vault, team, hold, leave, back, untouched };
}

it('takes an upload that the clock stops after a switch into no other workspace', async () => {
  const { hold, leave, untouched } = await two();
  const first = hold(() => Response.json({ error: 'device_clock' }, { status: 401 }));
  chooseFolder();
  await first.held();
  leave();
  fake.clock = 3 * MIN;
  first.release();
  expect(await alert()).toBeTruthy();
  right();
  await again();
  await untouched();
});

it('begins no other waiting upload in the workspace somebody switched to', async () => {
  const { vault, hold, leave, untouched } = await two();
  fake.clock = 3 * MIN;
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await alert()).toBeTruthy();
  await free();
  chooseFolder();
  await free();
  choose('late.txt');
  await free();
  right();
  const first = hold();
  await again();
  await first.held();
  leave();
  first.release();
  await untouched();
  expect(fake.uploads.size).toBe(0);
  expect(fake.feed.get(vault)!.length).toBe(2); // the folder that was under way
});

const SWITCHED = /You switched workspaces, so this was not done/;
it('ends a batch when its workspace is left, also for somebody who comes back at once', async () => {
  const { vault, hold, leave, back } = await two(), first = hold();
  choose('one.txt', 'two.txt');
  await first.held();
  leave(); back();
  first.release();
  expect(await screen.findByText(SWITCHED)).toBeTruthy();
  await free();
  // What was under way is saved, and shown to who is there again.
  expect(await screen.findByRole('button', { name: 'one.txt' })).toBeTruthy();
  expect(fake.requests.filter(r => r.method === 'POST' && r.url.startsWith(`/api/vaults/${vault}/`) && r.url.endsWith('/uploads'))).toHaveLength(1);
  choose('three.txt');
  expect(await screen.findByRole('button', { name: 'three.txt' })).toBeTruthy();
  expect(screen.queryByText('two.txt')).toBeNull();
});

it('says that a file was not saved when its workspace was left before its next try', async () => {
  const { hold, leave, untouched } = await two(), first = hold(() => Response.json({ error: 'moved' }, { status: 409 }));
  choose('late.txt');
  await first.held();
  leave();
  first.release();
  expect(await screen.findByText(SWITCHED)).toBeTruthy();
  await untouched();
  expect(fake.uploads.size).toBe(0);
});

it('shows a file that was saved only after somebody came back to its workspace', async () => {
  const { hold, leave, back } = await two(), first = hold(() => Response.json({ error: 'moved' }, { status: 409 }));
  choose('late.txt');
  await first.held();
  leave(); back();
  first.release();
  expect(await screen.findByRole('button', { name: 'late.txt' })).toBeTruthy();
  expect(screen.queryByText(SWITCHED)).toBeNull();
});

// The first workspace's upload got no answer that tells, and waits before it asks again. Meanwhile
// the clock closes the second workspace, which stays on the screen.
it('opens no workspace that somebody left for an upload that still waits', async () => {
  const { vault, team, leave } = await two();
  let lost = true;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (lost && String(input).endsWith('/complete')) { lost = false; return Response.json({}, { status: 502 }); }
    return fake.fetch(input, init);
  });
  choose('late.txt');
  expect(await screen.findByText(AGAIN)).toBeTruthy();
  const asks = Date.now() + 2_000;
  leave();
  expect(await screen.findByText('No files here yet')).toBeTruthy();
  await free();
  fireEvent.click(screen.getByRole('button', { name: 'New' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' }));
  const dialog = within(await screen.findByRole('dialog', { name: 'New folder' }));
  fireEvent.change(dialog.getByLabelText('Folder name'), { target: { value: 'Holiday' } });
  await joined(team);
  answering(url => url.includes('/records'));
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await dialog.findByText(WRONG)).toBeTruthy();
  const entries = fake.feed.get(vault)!.length;
  right();
  await new Promise(r => setTimeout(r, asks - Date.now() + 200));
  await waitFor(() => expect((dialog.getByRole('button', { name: 'Create' }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await screen.findByRole('button', { name: 'Holiday' })).toBeTruthy();
  expect(fake.feed.get(vault)).toHaveLength(entries);
  expect(fake.feed.get(team)).toHaveLength(1);
  expect(screen.queryByText('first')).toBeNull();
});

// With the clock over 5 minutes off the server itself refuses, before any checkpoint is compared.
it('keeps what is chosen after a refused upload or download, and the alert, until the clock is right', async () => {
  await opened();
  choose('a.txt');
  expect(await screen.findByRole('button', { name: 'a.txt' })).toBeTruthy();
  await free();
  fake.clock = 6 * MIN;
  choose('one.txt');
  expect(await alert()).toBeTruthy();
  await free();
  choose('late.txt', 'a.txt');
  await free();
  expect(await alert()).toBeTruthy();
  expect(screen.queryByRole('dialog')).toBeNull(); // not asked before the list can be trusted
  expect(rows().queryByText('late.txt')).toBeNull();
  right();
  await again();
  fireEvent.click(await screen.findByRole('button', { name: 'Keep both' }));
  for (const name of ['late.txt', 'a (2).txt']) expect(await screen.findByRole('button', { name })).toBeTruthy();
  await free();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  expect(await screen.findByRole('button', { name: 'one.txt' })).toBeTruthy();
});
it.each([['the server', () => { fake.clock = 6 * MIN; }], ['the encryption', () => {
  const real = fake.bridge.call;
  fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'openBegin') throw new ClockWrong(); return real<T>(action, input); };
}]])('trusts no list after a download that %s stopped for the clock', async (_, off) => {
  const { s, vault } = await ready();
  await s.upload(vault, '', new File(['text'], 'a.txt'), 'a.txt', () => {});
  const file = s.list('').find(i => i.name === 'a.txt')!;
  expect(s.isChecked(vault)).toBe(true);
  off();
  await expect(s.download(vault, file)).rejects.toBeInstanceOf(ClockWrong);
  expect(s.isChecked(vault)).toBe(false);
});

it('keeps the alert after an action that asked nobody', async () => {
  const { s } = await ready(), vault = await s.createWorkspaceVault('w2');
  fake.outcomes.push({ code: 'account_too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
  await shown(vault);
  const reset = await screen.findByRole('button', { name: 'Reset device record…' });
  fake.clock = 6 * MIN;
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await alert()).toBeTruthy();
  await free();
  vi.spyOn(VaultSession.prototype, 'recordResetURL').mockResolvedValue('https://id.example/seen-heads-reset');
  fireEvent.click(reset);
  fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Sign the reset' }));
  expect(await screen.findByRole('link', { name: /^Continue to / })).toBeTruthy();
  await free();
  expect(await alert()).toBeTruthy();
  vi.restoreAllMocks();
});

it('goes on with nothing else after a Retry that failed for another reason', async () => {
  await opened();
  fake.clock = 3 * MIN;
  choose('one.txt');
  expect(await alert()).toBeTruthy();
  await free();
  choose('late.txt');
  await free();
  fake.clock = 0;
  answering(url => url.endsWith('/uploads'), 413, 'No space left', 1);
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  expect(await rows().findByText('No space left')).toBeTruthy();
  await new Promise(r => setTimeout(r, 50));
  expect(screen.queryByText('late.txt')).toBeNull();
  await again();
  expect(await screen.findByRole('button', { name: 'late.txt' })).toBeTruthy();
  expect(screen.queryByText(WRONG)).toBeNull();
});

// A workspace with nothing earlier to compare with waits for the person's Open, and so do uploads.
it.each(['Open', 'Cancel'])('sends no waiting upload before the person chose Open: %s', async choice => {
  const vault = await opened();
  fake.clock = 3 * MIN;
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await alert()).toBeTruthy();
  await free();
  choose('late.txt');
  await free();
  right();
  fake.reduceUnfloored = true;
  localStorage.removeItem(`kydrive-vault-feed:u1:${vault}`);
  await again();
  expect(await screen.findByRole('heading', { name: 'Nothing earlier to compare with' })).toBeTruthy();
  await new Promise(r => setTimeout(r, 50));
  expect(fake.uploads.size).toBe(0);
  fireEvent.click(screen.getByRole('button', { name: choice }));
  if (choice === 'Open') expect(await screen.findByRole('button', { name: 'late.txt' })).toBeTruthy();
  else {
    expect(await screen.findByRole('heading', { name: 'Not opened' })).toBeTruthy();
    await new Promise(r => setTimeout(r, 50));
    expect(fake.uploads.size).toBe(0);
  }
});

it('opens a workspace that the clock closed with Retry on a row alone', async () => {
  const vault = await opened();
  await joined(vault);
  answering(url => url.includes('/records'));
  choose('one.txt');
  expect(await alert()).toBeTruthy();
  await free();
  right();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  expect(await screen.findByRole('button', { name: 'one.txt' })).toBeTruthy();
  await waitFor(() => expect(screen.queryByText(WRONG)).toBeNull());
});

it('gives a numbered file no name that a later one of the batch brings', async () => {
  await opened();
  choose('a.txt');
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  await free();
  choose('a.txt', 'a (2).txt', 'b.txt', 'b.txt');
  fireEvent.click(await screen.findByRole('button', { name: 'Keep both' }));
  await waitFor(() => expect(screen.getByText('5 files uploaded')).toBeTruthy());
  expect(rows().getAllByRole('listitem').map(r => r.querySelector('span')!.textContent)).toEqual(['a.txt', 'a (3).txt', 'a (2).txt', 'b.txt', 'b (2).txt']);
});
it('replaces a file with the first of two that have its name, and keeps the second beside it', async () => {
  await opened();
  choose('a.txt');
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  await free();
  choose('a.txt', 'a.txt');
  fireEvent.click(await screen.findByRole('button', { name: /^Replace/ }));
  await waitFor(() => expect(screen.getByText('3 files uploaded')).toBeTruthy());
  expect(await screen.findByRole('button', { name: 'a (2).txt' })).toBeTruthy();
  expect(screen.getAllByRole('button', { name: 'a.txt' })).toHaveLength(1);
});

it('gives every file of a batch its turn when the first fails', async () => {
  await opened();
  // The check that begins the first file's upload gets no answer, so there is no list to ask.
  answering(url => /\/api\/vaults\/[^/]+\/feed(\?|$)/.test(url), 503, 'Try again shortly', 1);
  choose('one.txt', 'two.txt', 'three.txt');
  await waitFor(() => expect(rows().getAllByRole('listitem')).toHaveLength(3));
  await waitFor(() => expect(rows().getAllByText('Done')).toHaveLength(2));
  await free();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  for (const name of ['one.txt', 'two.txt', 'three.txt']) expect(await screen.findByRole('button', { name })).toBeTruthy();
});

it('says only on its row that a file failed', async () => {
  await opened();
  answering(url => /\/api\/vaults\/[^/]+\/feed(\?|$)/.test(url), 503, 'Try again shortly', 1);
  choose('one.txt');
  expect(await screen.findByText('Try again shortly')).toBeTruthy();
  await free();
  expect(document.body.textContent).not.toMatch(/can't be listed/);
  expect(screen.getByText('first')).toBeTruthy();
});

it('gives no two files of a batch the same name, although the first is not there', async () => {
  await opened();
  choose('a.txt');
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  await free();
  choose('a (2).txt', 'a.txt');
  answering(url => /\/api\/vaults\/[^/]+\/feed(\?|$)/.test(url), 503, 'Try again shortly', 1);
  fireEvent.click(await screen.findByRole('button', { name: 'Keep both' }));
  await waitFor(() => expect(rows().getAllByText('Done')).toHaveLength(2));
  await free();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  for (const name of ['a.txt', 'a (2).txt', 'a (3).txt']) expect(await screen.findByRole('button', { name })).toBeTruthy();
});

it('numbers the files it keeps both of, also after one that failed', async () => {
  await opened();
  choose('a.txt', 'b.txt');
  await waitFor(() => expect(screen.getByText('2 files uploaded')).toBeTruthy());
  await free();
  choose('a.txt', 'b.txt');
  answering(url => /\/api\/vaults\/[^/]+\/feed(\?|$)/.test(url), 503, 'Try again shortly', 1);
  fireEvent.click(await screen.findByRole('button', { name: 'Keep both' }));
  await waitFor(() => expect(rows().getAllByText('Done')).toHaveLength(3));
  await free();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  for (const name of ['a.txt', 'b.txt', 'a (2).txt', 'b (2).txt']) expect(await screen.findByRole('button', { name })).toBeTruthy();
});

it('says the same with Retry as with Try again, and needs no Try again once it worked', async () => {
  await opened();
  fake.clock = 3 * MIN;
  choose('one.txt');
  expect(await alert()).toBeTruthy();
  await free();
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  await waitFor(() => expect(rows().getByText(WRONG)).toBeTruthy());
  await new Promise(r => setTimeout(r, 20));
  expect(await alert()).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/can't be listed/);
  fake.clock = 0;
  fireEvent.click(rows().getByRole('button', { name: 'Retry' }));
  expect(await screen.findByRole('button', { name: 'one.txt' })).toBeTruthy();
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull());
  expect(screen.queryByText(WRONG)).toBeNull();
});

// joined: somebody was added on another device, so the next check opens the workspace anew.
async function joined(vault: string) {
  const before = fake.records.get(vault)!, last = before.at(-1)!;
  fake.records.set(vault, [...before, { vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } }]);
  fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
  await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: last.sequence + 1 } }]) });
}
// The clock stops that: no workspace is open then.
it('keeps the uploads when the clock stopped the workspace from opening again', async () => {
  const vault = await opened();
  choose('one.txt');
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  await free();
  await joined(vault);
  answering(url => url.includes('/records'));
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await alert()).toBeTruthy();
  await free();
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  await free();
  await again();
  await free();
  expect(await alert()).toBeTruthy();
  expect(document.body.textContent).not.toMatch(/can't be listed|Open the encrypted workspace first/);
  expect(screen.getByText('1 file uploaded')).toBeTruthy();
  expect(screen.getByText('first')).toBeTruthy();
  right();
  await again();
  await waitFor(() => expect(screen.queryByText(WRONG)).toBeNull());
  expect(screen.getByText('1 file uploaded')).toBeTruthy();
  expect(await screen.findByLabelText('Choose files to upload')).toBeTruthy(); // open again
});

it('makes a folder once the clock is right, although no workspace stayed open', async () => {
  const vault = await opened();
  fireEvent.click(screen.getByRole('button', { name: 'New' }));
  fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' }));
  const dialog = within(await screen.findByRole('dialog', { name: 'New folder' }));
  fireEvent.change(dialog.getByLabelText('Folder name'), { target: { value: 'Holiday' } });
  await joined(vault);
  answering(url => url.includes('/records'));
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await dialog.findByText(WRONG)).toBeTruthy();
  right();
  await waitFor(() => expect((dialog.getByRole('button', { name: 'Create' }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(dialog.getByRole('button', { name: 'Create' }));
  expect(await screen.findByText('Holiday')).toBeTruthy();
  expect(screen.queryByText(WRONG)).toBeNull();
});

// The server forgot this browser, and after the new link the clock stops the workspace from opening.
it('keeps the uploads when the workspace opens anew', async () => {
  await opened();
  choose('one.txt');
  await waitFor(() => expect(screen.getByText('1 file uploaded')).toBeTruthy());
  await free();
  answering(url => /^\/api\/(vaults|vault-witness)\//.test(url), 401, 'Invalid device credential');
  fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
  expect(await screen.findByRole('heading', { name: 'Link this browser again' })).toBeTruthy();
  answering(url => url.includes('/records'));
  passphrase('Passphrase');
  await waitFor(() => expect((screen.getByRole('button', { name: 'Link this browser again' }) as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(screen.getByRole('button', { name: 'Link this browser again' }));
  expect(await alert()).toBeTruthy();
  right();
  await again();
  expect(await screen.findByText('first')).toBeTruthy();
  expect(screen.getByText('1 file uploaded')).toBeTruthy();
});

// setUp is a new account's first visit, up to its passphrase. The page makes one vault for a
// workspace, so each test has its own (id).
async function setUp(id: string) {
  fake.newPage(); resetVaultSession(); localStorage.clear();
  render(<EncryptedDrive workspace={{ ...ws(''), id }} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Set up encryption' }));
  await waitFor(() => screen.getByLabelText('Passphrase again'));
}
const passphrase = (...labels: string[]) => { for (const l of labels) fireEvent.change(screen.getByLabelText(l), { target: { value: PASSPHRASE } }); };
it.each([
  ['looking up its key', (url: string, method: string) => method === 'GET' && url === '/api/vault-keys/u1'],
  ['registering the recovery key', (url: string, method: string) => method === 'POST' && url === '/api/vault-recovery'],
])('finishes a setup that the clock stopped at %s, and shows the recovery key', async (_, at) => {
  await setUp(at.toString());
  answering(at);
  passphrase('Passphrase', 'Passphrase again');
  const create = async () => fireEvent.click(await screen.findByRole('button', { name: 'Create encryption key' }));
  // Stopped before it made a key, the page gives the form back as it was.
  const goOn = async () => { await again(); if (!localStorage.getItem('kydrive-vault-key:u1')) await create(); };
  await create();
  expect(await alert()).toBeTruthy();
  await goOn();
  expect(await alert()).toBeTruthy(); // still wrong
  expect(screen.queryByRole('heading', { name: 'Save your recovery key' })).toBeNull();
  right();
  await goOn();
  expect(await screen.findByRole('heading', { name: 'Save your recovery key' })).toBeTruthy();
  expect(screen.getByLabelText('Recovery key').textContent).not.toBe('');
  expect(fake.keys.has('u1')).toBe(true);
  expect(fake.records.size).toBe(0); // nothing opens before it is saved
  expect(approvals()).toBe(1);
  fireEvent.click(screen.getByRole('button', { name: 'I saved my recovery key' }));
  await waitFor(() => expect(fake.records.size).toBe(1));
  expect(new Set(fake.recoveryPosts).size).toBe(1); // the same registration, however often it is asked
});

it('gives a form back as it was filled in when the key did not open yet', async () => {
  const { vault } = await ready();
  fake.newPage(); resetVaultSession(); localStorage.clear();
  render(<EncryptedDrive workspace={ws(vault)} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Set up encryption' }));
  fireEvent.change(await screen.findByLabelText('Recovery key'), { target: { value: 'typed by hand' } });
  passphrase('Passphrase', 'Passphrase again');
  const linked = approvals();
  answering(url => url === '/api/vault-recovery');
  fireEvent.click(screen.getByRole('button', { name: 'Restore key' }));
  expect(await alert()).toBeTruthy();
  await again();
  expect((await screen.findByLabelText('Recovery key') as HTMLInputElement).value).toBe('typed by hand');
  expect(approvals()).toBe(linked); // not linked once more
});

// A workspace whose files are older stays that, with the clock said below it.
it('shows a refused workspace before the clock', async () => {
  const { vault } = await ready();
  fake.recordCode = 'rolled_back';
  answering(url => url.includes('/notices'));
  await shown(vault);
  expect(await screen.findByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
  const clock = await alert();
  expect(screen.getByRole('alert', { name: 'These files are older than before' }).compareDocumentPosition(clock)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  expect(screen.queryByText('first')).toBeNull();
  // A clock that was right after all, and the refusal is gone: Try again opens it.
  right(); fake.recordCode = null;
  await again();
  expect(await screen.findByText('first')).toBeTruthy();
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
