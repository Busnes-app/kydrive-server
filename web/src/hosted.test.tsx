import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { Drive } from './pages/Drive';
import { SharedView } from './pages/drive/SharedView';
import { ShareDialog } from './pages/drive/ShareDialog';
import { GuestPage } from './pages/GuestPage';
import { Settings } from './pages/Settings';
import type { Workspace } from './pages/drive/client';

// Every route a hosted (multi-tenant) server answers 403 e2e_only (internal/api/hosted_plaintext.go).
const refused = [
  /^\/api\/drive\/workspaces\/[^/]+\/(documents|uploads|upload-sessions)(\?|$)/,
  /^\/api\/drive\/upload-sessions\//,
  /^\/api\/drive\/files\/[^/]+\/download$/,
  /^\/api\/drive\/(files|folders)\/[^/]+\/guest-links$/,
  /^\/api\/public\/links\//,
];
const isRefused = (url: string) => refused.some(r => r.test(url));

afterEach(() => { cleanup(); vi.unstubAllGlobals(); history.replaceState(null, '', '/'); });

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const vaultOn = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: 'http://localhost:3000', steward: false };

// server answers like a drive with one plaintext file, one shared folder and guest links on;
// it records every URL requested.
function server(hosted: boolean, vault: unknown = { enabled: false }) {
  const urls: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    urls.push(url);
    if (url === '/api/settings') return json(hosted ? { e2e_only: true, sso_required: true } : {});
    if (url === '/api/vault/config') return json(vault);
    if (url === '/api/auth/me') return json({ authenticated: true, user: { id: 'u1', username: 'ann', display_name: 'Ann Lee', role: 'user' } });
    if (url.startsWith('/api/drive/workspaces?') || url === '/api/drive/workspaces') return json([team]);
    if (/\/files\?trash=/.test(url)) return json([{ id: 'f1', name: 'plan.txt', parent: '', revision: 1, size: 4, trashed: false }]);
    if (url === '/api/drive/shared-with-me') return json([
      { kind: 'folder', id: 'd1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Budgets', role: 'editor' },
      { kind: 'file', id: 'f9', workspace: 'w2', workspace_name: 'Ann Lee', parent: '', name: 'draft.txt', role: 'reader' },
    ]);
    if (url === '/api/drive/folders/d1/children') return json({ folders: [], files: [{ id: 'f2', name: 'q1.excalidraw', parent: 'd1', revision: 2, size: 2048, trashed: false }] });
    if (url === '/api/drive/guest-links-policy') return json({ enabled: true, max_days: 30 });
    if (url === '/api/public/links/view') return json({ name: 'Drop', kind: 'folder', upload_only: false, path: [], items: [{ kind: 'file', id: 'f1', name: 'plan.txt', size: 4 }] });
    if (/\/(shares|guest-links|folders\?trash=.*|grants)$/.test(url) || url.endsWith('folders?trash=false')) return json([]);
    return json({});
  }));
  return urls;
}
const team: Workspace = { id: 'w1', name: 'Team', role: 'manager', kind: 'shared', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 1, vault: null };

function Harness({ hosted }: { hosted: boolean }) {
  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
  return <Drive hosted={hosted} admin={false} workspaces={workspaces} onWorkspacesChange={setWorkspaces} selected="w1" onSelectWorkspace={() => {}} openInNewTab={false} userId="u1" />;
}

// noRefusedLinks fails on any link or form in the page that points at a refused route.
function noRefusedLinks() {
  const targets = [...document.querySelectorAll('[href]')].map(e => e.getAttribute('href') ?? '').concat([...document.querySelectorAll('form[action]')].map(e => e.getAttribute('action') ?? ''));
  expect(targets.filter(isRefused)).toEqual([]);
}

const settle = () => new Promise(r => setTimeout(r, 30));

describe('hosted (e2e_only) web client', () => {
  it('app: reads e2e_only from the settings and opens no plaintext view', async () => {
    const urls = server(true);
    const { App } = await import('./App');
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Encrypted files are unavailable on this server right now' })).toBeTruthy();
    await settle();
    noRefusedLinks();
    expect(urls.filter(isRefused)).toEqual([]);
  });

  it('app: links no program on hosted, from the settings or from a link request', async () => {
    server(true);
    history.replaceState(null, '', '/#/settings/devices');
    const { App } = await import('./App');
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Devices' })).toBeTruthy();
    await settle();
    expect(screen.queryByRole('button', { name: 'Link a phone' })).toBeNull();
    cleanup();
    const link = { redirect: 'http://127.0.0.1:53682/cb', challenge: 'E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM', state: 'xyz', name: 'Work laptop', platform: 'windows' };
    sessionStorage.setItem('ky-pending-device-link', '?' + new URLSearchParams(link).toString());
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Link a computer' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Approve' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(sessionStorage.getItem('ky-pending-device-link')).toBeNull();
  });

  it('app: Shared with me knows whose browser it is', async () => {
    server(false);
    localStorage.setItem('kydrive-vault-workspace:u1:w1', 'v');
    const { App } = await import('./App');
    render(<App />);
    fireEvent.click(await screen.findByRole('button', { name: /Shared with me/ }));
    expect(await screen.findByText('draft.txt')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'This isn\'t the encrypted folder this browser knows' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Budgets' })).toBeNull();
    localStorage.clear();
  });

  it('drive: never shows the plaintext view or requests a refused route', async () => {
    for (const [vault, title] of [[{ enabled: false }, 'Encrypted files are unavailable on this server right now'], [vaultOn, 'Encrypted files only']] as const) {
      const urls = server(true, vault);
      render(<Harness hosted />);
      expect(await screen.findByRole('heading', { name: title })).toBeTruthy();
      await settle();
      expect(screen.queryByRole('button', { name: /Upload files/ })).toBeNull();
      expect(screen.queryByRole('button', { name: 'New' })).toBeNull();
      expect(screen.queryByText('plan.txt')).toBeNull();
      noRefusedLinks();
      expect(urls.filter(isRefused)).toEqual([]);
      cleanup();
    }
  });

  it('drive: single tenant keeps the plaintext view with uploads and downloads', async () => {
    server(false);
    render(<Harness hosted={false} />);
    expect((await screen.findByRole('link', { name: 'plan.txt' })).getAttribute('href')).toBe('/api/drive/files/f1/download');
    expect(screen.getByRole('button', { name: /Upload files/ })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'New' }));
    expect(await screen.findByRole('menuitem', { name: 'New whiteboard' })).toBeTruthy();
  });

  it('shared with me: no download, editor, upload, new item or rename on hosted', async () => {
    const urls = server(true);
    render(<SharedView hosted openInNewTab={false} />);
    expect(await screen.findByText('draft.txt')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'draft.txt' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Actions for draft.txt' }));
    expect(screen.queryByRole('menuitem', { name: 'Download' })).toBeNull();
    fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
    fireEvent.click(screen.getByRole('button', { name: 'Budgets' }));
    expect(await screen.findByText('q1.excalidraw')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'q1.excalidraw' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'New' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Actions for q1.excalidraw' }));
    expect(await screen.findByRole('menuitem', { name: 'Move to trash' })).toBeTruthy();
    expect(screen.queryByRole('menuitem', { name: 'Rename' })).toBeNull();
    noRefusedLinks();
    expect(urls.filter(isRefused)).toEqual([]);
  });

  it('shared with me: single tenant still offers download, upload and new document', async () => {
    server(false);
    render(<SharedView openInNewTab={false} />);
    expect((await screen.findByRole('link', { name: 'draft.txt' })).getAttribute('href')).toBe('/api/drive/files/f9/download');
    fireEvent.click(screen.getByRole('button', { name: 'Budgets' }));
    expect(await screen.findByRole('link', { name: 'q1.excalidraw' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Upload files' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'New' }));
    expect(await screen.findByRole('menuitem', { name: 'New whiteboard' })).toBeTruthy();
  });

  it('share dialog: guest links only off hosted', async () => {
    for (const hosted of [true, false]) {
      const urls = server(hosted);
      render(<ShareDialog hosted={hosted} kind="file" id="f1" name="plan.txt" groups={[]} maxRole="manager" onClose={() => {}} />);
      await waitFor(() => expect(urls).toContain('/api/drive/files/f1/shares'));
      await settle();
      expect(urls.filter(isRefused)).toEqual(hosted ? [] : ['/api/drive/files/f1/guest-links']);
      expect(urls.includes('/api/drive/guest-links-policy')).toBe(!hosted);
      cleanup();
    }
  });

  it('guest page: hosted says links are unavailable and calls no public link route', async () => {
    history.replaceState(null, '', '/g/#tok123');
    const urls = server(true);
    render(<GuestPage />);
    expect(await screen.findByRole('heading', { name: 'Links like this are not available here' })).toBeTruthy();
    await settle();
    noRefusedLinks();
    expect(urls.filter(isRefused)).toEqual([]);
  });

  it('guest page: single tenant opens the link', async () => {
    history.replaceState(null, '', '/g/#tok123');
    const urls = server(false);
    render(<GuestPage />);
    expect(await screen.findByText('plan.txt')).toBeTruthy();
    expect(urls).toContain('/api/public/links/view');
  });

  it('server settings: the guest link policy is not offered on hosted', async () => {
    for (const hosted of [true, false]) {
      const urls = server(hosted);
      render(<Settings settings={hosted ? { e2e_only: true } : {}} onOpenAppearance={() => {}} />);
      expect(await screen.findByRole('tab', { name: 'Trash' })).toBeTruthy();
      expect(!!screen.queryByRole('tab', { name: 'Guest links' })).toBe(!hosted);
      await settle();
      expect(urls.filter(isRefused)).toEqual([]);
      cleanup();
    }
  });
});
