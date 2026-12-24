import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { FakeVault, LINK_KEY, installLocks } from './fake.test-support';
import { VaultSession, resetVaultSession } from './client';
import { toBase64 } from './bridge';
import { linkURL, openLink, parseFragment, sealLink, takeShareFragment } from './links';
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
const { PublicLinkDialog } = await import('./PublicLinkDialog');
const { PublicLinks } = await import('./PublicLinks');
const { SharePage, ReportSlot } = await import('../pages/SharePage');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const PASSPHRASE = 'correct horse battery staple';
const enc = new TextEncoder();
let saved: { name: string; url: string }[];

beforeEach(() => {
  installLocks();
  fake = new FakeVault(); localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch);
  saved = [];
  URL.createObjectURL = vi.fn(() => 'blob:saved');
  URL.revokeObjectURL = vi.fn();
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { saved.push({ name: this.download, url: this.href }); });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); history.replaceState(null, '', '/'); });

// leaks lists the requests that carry any of the secrets, in any common encoding.
function leaks(secrets: string[]) {
  const forms = secrets.flatMap(x => [x, encodeURIComponent(x), toBase64(enc.encode(x)).slice(0, 16)]);
  return fake.requests.filter(r => { const seen = [r.url, ...Object.values(r.headers), new TextDecoder('latin1').decode(r.body)].join('\n'); return forms.some(f => seen.includes(f)); })
    .map(r => `${r.method} ${r.url}`);
}

const sealed = () => Promise.resolve({ sealed: new Blob([new Uint8Array(1000).fill(0x5a)]), key: LINK_KEY });

describe('PublicLinkDialog', () => {
  it('explains each refusal in plain words and offers no Create', async () => {
    const said: Record<string, RegExp> = {
      payment_required: /No payment is recorded yet/, warm_up: /7 days after your organisation’s first payment, on/,
      suspended: /suspended for this account .* until/, closed: /closed for this account after repeated copyright complaints/,
    };
    for (const [reason, text] of Object.entries(said)) {
      fake.sharing = { allowed: false, reason, until: reason === 'closed' || reason === 'payment_required' ? undefined : 1800000000, warnings: [] };
      render(<PublicLinkDialog name="a.txt" seal={sealed} onClose={() => {}} onWiped={() => {}} />);
      expect(await screen.findByText(text)).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Create link' })).toBeNull();
      cleanup();
    }
    expect(fake.requests.every(r => r.method === 'GET' && r.url === '/api/public-links/status')).toBe(true);
  });

  it('offers 7 days and 100 downloads, keeps the limits in range and sends the chosen ones', async () => {
    const seal = vi.fn(sealed);
    render(<PublicLinkDialog name="a.txt" seal={seal} onClose={() => {}} onWiped={() => {}} />);
    const days = await screen.findByLabelText('Expires after (days)') as HTMLInputElement, downloads = screen.getByLabelText('Download limit') as HTMLInputElement;
    expect([days.value, downloads.value, days.max, downloads.max]).toEqual(['7', '100', '30', '100']);
    expect(screen.getByText(/Anyone with the link can download this file, without an account, until it expires/)).toBeTruthy();
    const create = screen.getByRole('button', { name: 'Create link' }) as HTMLButtonElement;
    for (const [d, n] of [[0, 5], [31, 5], [3, 0], [3, 101], [2.5, 5]]) {
      fireEvent.change(days, { target: { value: String(d) } });
      fireEvent.change(downloads, { target: { value: String(n) } });
      expect(create.disabled, `${d} days, ${n} downloads`).toBe(true);
    }
    fireEvent.change(days, { target: { value: '3' } });
    fireEvent.change(downloads, { target: { value: '5' } });
    expect(seal).not.toHaveBeenCalled();
    fireEvent.click(create);
    const url = await screen.findByLabelText('Public link') as HTMLInputElement;
    const post = fake.requests.find(r => r.method === 'POST' && r.url === '/api/public-links')!;
    expect(JSON.parse(new TextDecoder().decode(post.body))).toEqual({ size: 1000, expires_in_days: 3, max_downloads: 5 });
    const [id] = [...fake.links.keys()];
    expect(url.value).toBe(`${location.origin}/s/#${id}.${LINK_KEY}`);
    expect(fake.links.get(id)!.link.status).toBe('active');
    expect(fake.requests.find(r => r.method === 'PUT')!.headers['content-range']).toBe('bytes 0-999/1000');
    expect(leaks([LINK_KEY])).toEqual([]);
  });

  it('asks the user to confirm it is them when the server wants a step-up', async () => {
    fake.stepUp = true;
    render(<PublicLinkDialog name="a.txt" seal={sealed} onClose={() => {}} onWiped={() => {}} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Create link' }));
    const confirm = await screen.findByRole('dialog', { name: "Confirm it's you" });
    fireEvent.change(within(confirm).getByLabelText('Password'), { target: { value: 'pw' } });
    fireEvent.click(within(confirm).getByRole('button', { name: 'Confirm' }));
    expect(await screen.findByLabelText('Public link')).toBeTruthy();
    expect(fake.requests.filter(r => r.url === '/api/public-links').length).toBe(2);
  });
});

describe('public links from the encrypted drive', () => {
  // openDrive puts one file in a fresh vault and unlocks the drive showing it.
  async function openDrive(content: string) {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE); s.recoverySaved();
    const vault = await s.createWorkspaceVault('w1');
    await s.open(vault);
    await s.loadTree();
    await s.upload(vault, '', new File([content], 'quarterly-report.txt'), 'quarterly-report.txt', () => {});
    resetVaultSession();
    fake.requests = [];
    const ws: Workspace = { id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 1, vault };
    render(<Framed><EncryptedDrive workspace={ws} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} /></Framed>);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByRole('button', { name: 'Actions for quarterly-report.txt' });
    await waitFor(() => expect(fake.requests.some(r => r.url === '/api/public-links/status')).toBe(true));
  }

  it('decrypts the file, seals it to a fresh key and never sends the key, the plaintext or the name', async () => {
    const content = 'PUBLIC SECRET CONTENT '.repeat(60000);
    await openDrive(content);
    fireEvent.click(screen.getByRole('button', { name: 'Actions for quarterly-report.txt' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Public link' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Create link' }));
    const url = (await screen.findByLabelText('Public link', {}, { timeout: 5000 }) as HTMLInputElement).value;
    const { id, key } = parseFragment(url.split('#')[1])!;
    expect(key.startsWith(LINK_KEY)).toBe(true);
    // The ciphertext uploaded is the sealed copy of the whole file.
    const parts = fake.links.get(id)!.parts;
    expect(parts.reduce((n, p) => n + p.length, 0)).toBe(enc.encode(content).length);
    expect(leaks([key, LINK_KEY, 'PUBLIC SECRET CONTENT', 'quarterly-report', PASSPHRASE])).toEqual([]);
    expect(screen.getByText(NOTICE)).toBeTruthy();
  });

  it('offers no Public link while sharing is off', async () => {
    fake.sharing = { allowed: false, reason: 'warm_up', until: 1800000000, warnings: [] };
    await openDrive('x');
    fireEvent.click(screen.getByRole('button', { name: 'Actions for quarterly-report.txt' }));
    expect(await screen.findByRole('menuitem', { name: 'Rename' })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: 'Public link' })).toBeNull();
  });

  it('frees the handle when sealing or opening fails', async () => {
    const bytes = fake.bridge.bytes;
    fake.bridge.bytes = () => { throw new Error('boom'); };
    await expect(sealLink(fake.bridge, 'z.bin', new Blob(['abc']))).rejects.toThrow('boom');
    await expect(openLink(fake.bridge, LINK_KEY, new Response('abc').body)).rejects.toThrow('boom');
    fake.bridge.bytes = bytes;
    expect(fake.closed.length).toBe(2);
  });

  it('seals in slices', async () => {
    const plain = new Blob([new Uint8Array((1 << 20) * 2 + 5)]);
    const { sealed: out, key } = await sealLink(fake.bridge, 'z.bin', plain);
    expect(out.size).toBe(plain.size);
    expect(new Uint8Array(await out.arrayBuffer()).every(b => b === 0x5a)).toBe(true);
    expect(fake.linkNames.get(key)).toBe('z.bin');
  });
});

describe('PublicLinks', () => {
  it('lists links with expiry and downloads, revokes after confirming, and acknowledges warnings', async () => {
    fake.links.set('L1aaaaaaaaaaaaaaaaaaaa', { link: { id: 'L1aaaaaaaaaaaaaaaaaaaa', status: 'active', size: 2048, received: 2048, created_at: 1800000000, expires_at: 1800604800, max_downloads: 100, downloads: 3 }, parts: [] });
    fake.links.set('L2aaaaaaaaaaaaaaaaaaaa', { link: { id: 'L2aaaaaaaaaaaaaaaaaaaa', status: 'revoked', revoke_reason: 'takedown', size: 10, received: 10, created_at: 1700000000, expires_at: 1700604800, max_downloads: 5, downloads: 5 }, parts: [] });
    fake.sharing = { allowed: true, warnings: [{ id: 's1', notice: 'DMCA-42', step: 1, created_at: 1800000000, acknowledged: false }] };
    render(<PublicLinks />);
    const table = await screen.findByRole('table', { name: 'Public links' });
    expect(within(table).getByText('3 of 100')).toBeTruthy();
    expect(within(table).getByText('Revoked after a copyright complaint')).toBeTruthy();
    expect(table.querySelectorAll('time').length).toBe(4);
    const warning = screen.getByRole('alert');
    expect(warning.textContent).toContain('A copyright complaint removed one of your public links');
    expect(warning.textContent).toContain('DMCA-42');
    fireEvent.click(within(warning).getByRole('button', { name: 'Acknowledge' }));
    await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
    expect(fake.requests.some(r => r.method === 'POST' && r.url === '/api/public-links/warnings/s1/acknowledge')).toBe(true);

    const revokes = within(table).getAllByRole('button', { name: 'Revoke' });
    expect(revokes.length).toBe(1);
    fireEvent.click(revokes[0]);
    fireEvent.click(await screen.findByRole('button', { name: 'Revoke link' }));
    await waitFor(() => expect(within(screen.getByRole('table', { name: 'Public links' })).queryByRole('button', { name: 'Revoke' })).toBeNull());
    expect(fake.requests.some(r => r.method === 'DELETE' && r.url === '/api/public-links/L1aaaaaaaaaaaaaaaaaaaa')).toBe(true);
  });

  it('shows a refusal and the step 2 warning', async () => {
    fake.sharing = { allowed: false, reason: 'suspended', until: 1800000000, warnings: [{ id: 's2', notice: 'N-2', step: 2, created_at: 1800000000, acknowledged: false }] };
    render(<PublicLinks />);
    expect(await screen.findByText(/suspended new ones for 30 days/)).toBeTruthy();
    expect(screen.getByText(/suspended for this account after a second copyright complaint/)).toBeTruthy();
    expect(screen.getByText('You have no public links.')).toBeTruthy();
  });
});

describe('SharePage', () => {
  async function makeLink(name = 'holiday photo.jpg', content = 'SHARED BYTES '.repeat(1000)) {
    const { sealed: out, key } = await sealLink(fake.bridge, name, new Blob([content]));
    const made = await fake.fetch('/api/public-links', { method: 'POST', body: JSON.stringify({ size: out.size }) }).then(r => r.json()) as { link: { id: string } };
    const { id } = made.link;
    await fake.fetch(`/api/public-links/${id}/upload`, { method: 'PUT', body: new Uint8Array(await out.arrayBuffer()) });
    await fake.fetch(`/api/public-links/${id}/complete`, { method: 'POST' });
    fake.requests = [];
    return { id, key, content };
  }

  it('clears the fragment before the first request, sends only the id and saves after the end check', async () => {
    const { id, key, content } = await makeLink();
    history.replaceState(null, '', `/s/#${id}.${key}`);
    const hashes: string[] = [];
    const server = fake.fetch;
    vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => { hashes.push(location.hash); return server(input, init); });
    const fragment = takeShareFragment();
    expect(fragment).toBe(`${id}.${key}`);
    expect(location.href).toBe(`${location.origin}/s/`);
    render(<SharePage fragment={fragment} />);
    expect(screen.getByText(NOTICE)).toBeTruthy();
    fireEvent.click(await screen.findByRole('button', { name: 'Download' }));
    expect(await screen.findByText('Saved holiday photo.jpg.')).toBeTruthy();
    expect(saved.map(s => s.name)).toEqual(['holiday photo.jpg']);
    const blob = (URL.createObjectURL as ReturnType<typeof vi.fn>).mock.calls[0][0] as Blob;
    expect(await blob.text()).toBe(content);
    expect(hashes.length).toBe(2);
    expect(hashes.every(h => h === '')).toBe(true);
    expect(fake.requests.map(r => `${r.method} ${r.url}`)).toEqual([`GET /api/public/${id}`, `GET /api/public/${id}/content`]);
    expect(leaks([key, 'holiday photo'])).toEqual([]);
  });

  it('saves nothing when the end check fails', async () => {
    const { id, key } = await makeLink();
    fake.linkFailEnd = true;
    render(<SharePage fragment={`${id}.${key}`} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Download' }));
    expect(await screen.findByText(/The file could not be opened/)).toBeTruthy();
    expect(saved).toEqual([]);
    expect(URL.createObjectURL).not.toHaveBeenCalled();
  });

  it('says one thing for an unknown, expired or revoked link', async () => {
    const { id, key } = await makeLink();
    render(<SharePage fragment={`ZZZZZZZZZZZZZZZZZZZZZZ.${key}`} />);
    expect(await screen.findByText('This link is not available.')).toBeTruthy();
    cleanup();
    fake.links.get(id)!.link.status = 'revoked';
    render(<SharePage fragment={`${id}.${key}`} />);
    expect(await screen.findByText('This link is not available.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Download' })).toBeNull();
  });

  it('says to try again when the server is unavailable', async () => {
    const { id, key } = await makeLink();
    vi.stubGlobal('fetch', async () => new Response('{"code":"unavailable"}', { status: 503 }));
    render(<SharePage fragment={`${id}.${key}`} />);
    expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
    expect(screen.queryByText('This link is not available.')).toBeNull();
  });

  it('refuses an incomplete fragment without a request', () => {
    render(<SharePage fragment="AbCdEfGhIjKlMnOpQrStUv" />);
    expect(screen.getByText(/This link is incomplete/)).toBeTruthy();
    expect(fake.requests).toEqual([]);
  });

  it('has a Report slot that renders nothing', () => {
    const { container } = render(<ReportSlot id="x" />);
    expect(container.innerHTML).toBe('');
  });

  it('builds and parses /s/#<id>.<key>', () => {
    expect(linkURL('AbCdEfGhIjKlMnOpQrStUv', LINK_KEY, 'https://drive.test')).toBe(`https://drive.test/s/#AbCdEfGhIjKlMnOpQrStUv.${LINK_KEY}`);
    expect(parseFragment(`AbCdEfGhIjKlMnOpQrStUv.${LINK_KEY}`)).toEqual({ id: 'AbCdEfGhIjKlMnOpQrStUv', key: LINK_KEY });
    for (const bad of ['', 'short.KEY', `AbCdEfGhIjKlMnOpQrStUv.`, `AbCdEfGhIjKlMnOpQrStU!.${LINK_KEY}`, `AbCdEfGhIjKlMnOpQrStUv.${LINK_KEY}#x`]) expect(parseFragment(bad)).toBeNull();
  });
});
