import { afterEach, expect, it, vi } from 'vitest';
import { brandLine, names } from './brand';
import * as keyring from './vault/keyring';
import { histories } from './vault/history';
import { markSignedOut, signedOut } from './signedOut';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';

const admin = { id: 'admin-test', username: 'admin', display_name: 'Administrator', role: 'admin' };

vi.mock('./pages/Login', () => ({
  Login: ({ onSuccess, domainRouting }: { onSuccess: (u: unknown) => void; domainRouting: boolean }) =>
    <button data-domain-routing={domainRouting} onClick={() => onSuccess(admin)}>Fake sign in</button>,
}));

afterEach(() => { cleanup(); vi.unstubAllGlobals(); history.replaceState(null, '', '/'); });

it('uses hosted SSO recovery rather than the local prompt when there is no session', async () => {
  history.replaceState(null, '', '/login?sso_failed=1');
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => Response.json(
    String(input) === '/api/settings?sso_route=1' ? { sso_required: true, sso_enabled: true } : { authenticated: false },
  )));
  const { App } = await import('./App');
  render(<App />);
  await screen.findByRole('button', { name: 'Try again' });
  expect(screen.queryByRole('button', { name: 'Fake sign in' })).toBeNull();
  expect(screen.queryByRole('textbox')).toBeNull();
});

it('loads sign-in routing again after replacing a temporary password', async () => {
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    switch (String(input)) {
      case '/api/auth/me':
        return Response.json({ authenticated: true, user: { ...admin, must_change_password: true } });
      case '/api/settings':
        return Response.json({ sso_enabled: true });
      case '/api/auth/change-password':
        return Response.json({});
      case '/api/settings?sso_route=1':
        return Response.json({ sso_enabled: true, sso_domain_routing: true });
      default:
        throw new Error('Unexpected request');
    }
  }));
  const { App } = await import('./App');
  render(<App />);
  fireEvent.change(await screen.findByLabelText('Current password'), { target: { value: 'disposable-old-password' } });
  for (const label of ['New password', 'Confirm new password']) {
    fireEvent.change(screen.getByLabelText(label, { exact: true }), { target: { value: 'disposable-new-password' } });
  }
  fireEvent.click(screen.getByRole('button', { name: 'Change password' }));
  expect((await screen.findByRole('button', { name: 'Fake sign in' })).getAttribute('data-domain-routing')).toBe('true');
});

it('keeps the session on a failed sign-out and resets the shell on success', async () => {
  const { App } = await import('./App');
  // The first click fails twice (with one retry after /api/auth/me); the second succeeds.
  const logouts = [new Response('{}', { status: 500 }), new Response('{}', { status: 503 }), new Response('{}', { status: 200 })];
  const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url === '/api/auth/logout') return logouts.shift()!;
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin, open_in_new_tab: true });
    if (url === '/api/settings' || url === '/api/settings?sso_route=1') return Response.json({ app_name: 'Test Server' });
    if (url.startsWith('/api/drive/workspaces') && init?.method === undefined) return Response.json([]);
    return Response.json({});
  });
  vi.stubGlobal('fetch', fetcher);
  render(<App />);

  fireEvent.click(await screen.findByRole('button', { name: 'Server settings' }));
  await waitFor(() => expect(screen.getByRole('button', { name: 'Server settings' }).getAttribute('aria-current')).toBe('page'));

  fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
  expect((await screen.findByText(/Sign out failed, so you are still signed in/)).closest('[role="alert"]')).toBeTruthy();
  expect(screen.getAllByRole('button', { name: 'Sign out' })[0]).toBeTruthy();

  // The settings here name no keyring; whoever signs out by hand still leaves no key and no list of saved files.
  const forgot = vi.spyOn(histories, 'drop').mockResolvedValue(), cleared = vi.spyOn(keyring, 'clearKeyring').mockResolvedValue();
  keyring.setKeyringScope(['https://id.example', 'org-a', 'sub-1', 'client-1']);
  const settingsReads = fetcher.mock.calls.filter(([u]) => String(u) === '/api/settings').length;
  fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
  fireEvent.click(await screen.findByRole('button', { name: 'Fake sign in' }));
  await waitFor(() => expect(screen.getByRole('button', { name: 'Server settings' }).getAttribute('aria-current')).toBeNull());
  expect(screen.queryByText(/Sign out failed/)).toBeNull();
  expect(fetcher.mock.calls.filter(([u]) => String(u) === '/api/settings').length).toBeGreaterThan(settingsReads);
  expect(forgot).toHaveBeenCalledWith(admin.id, ['export-folder', 'export-zip']);
  expect(cleared).toHaveBeenCalled();
  keyring.setKeyringScope(null);
});

it('keeps the session when sign-out cannot reach the server', async () => {
  const { App } = await import('./App');
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/logout') throw new TypeError('offline');
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
    return Response.json(url.startsWith('/api/drive/workspaces') ? [] : {});
  }));
  render(<App />);
  fireEvent.click((await screen.findAllByRole('button', { name: 'Sign out' }))[0]);
  expect((await screen.findByRole('alert')).textContent).toContain('Sign out failed');
  expect(screen.queryByRole('button', { name: 'Fake sign in' })).toBeNull();
});

it('loads the app rail once after sign-in, drops entries that are not https and clears it on sign-out', async () => {
  const { App } = await import('./App');
  const fetcher = vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
    if (url === '/api/suite/apps') return Response.json({ apps: [
      { id: 'kypost', name: 'KyPost', url: 'https://mail.example.com/api/auth/oidc/login' },
      { id: 'evil', name: 'Evil', url: 'javascript:alert(1)' },
    ] });
    return Response.json(url.startsWith('/api/drive/workspaces') ? [] : {});
  });
  vi.stubGlobal('fetch', fetcher);
  render(<App />);
  const rails = await screen.findAllByRole('navigation', { name: 'Apps' });
  expect(rails).toHaveLength(2);
  expect(screen.getAllByRole('link', { name: 'KyPost' })).toHaveLength(2);
  expect(screen.queryByRole('link', { name: 'Evil' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Server settings' }));
  expect(fetcher.mock.calls.filter(([u]) => String(u) === '/api/suite/apps').length).toBe(1);
  fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
  await screen.findByRole('button', { name: 'Fake sign in' });
  expect(screen.queryByRole('navigation', { name: 'Apps' })).toBeNull();
});

it('shows no app rail when the server has no list', async () => {
  const { App } = await import('./App');
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
    if (url === '/api/suite/apps') return new Response('{}', { status: 500 });
    return Response.json(url.startsWith('/api/drive/workspaces') ? [] : {});
  }));
  render(<App />);
  await screen.findAllByRole('button', { name: 'Sign out' });
  await new Promise(r => setTimeout(r, 0));
  expect(screen.queryByRole('navigation', { name: 'Apps' })).toBeNull();
});

it('keeps Settings behind the footer gear, with a tab and an address per section', async () => {
  const { App } = await import('./App');
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: { ...admin, sso_provider: 'local' } });
    return Response.json(url.startsWith('/api/drive/workspaces') || url.startsWith('/api/devices') ? [] : {});
  }));
  render(<App />);
  const nav = await screen.findByRole('navigation', { name: 'Primary' });
  for (const label of ['Account', 'Appearance', 'Settings']) expect(within(nav).queryByRole('button', { name: label })).toBeNull();
  expect(screen.queryByText('Preferences')).toBeNull();
  expect(screen.queryByText('Sign out')).toBeNull();
  const gear = screen.getAllByRole('button', { name: 'Settings' })[0];
  expect(gear.getAttribute('aria-haspopup')).toBe('menu');
  fireEvent.click(gear);
  // The menu opens asynchronously; wait for its item rather than racing the open.
  const account = await screen.findByRole('menuitem', { name: 'Account' }, { timeout: 5000 });
  expect(document.getElementById(gear.getAttribute('aria-controls')!)?.contains(account)).toBe(true);
  expect(account.getAttribute('href')).toBe('#/settings/account');
  location.hash = '/settings/account';
  const tabs = await screen.findByRole('navigation', { name: 'Settings sections' });
  expect(within(tabs).getAllByRole('link').map(a => a.textContent)).toEqual(['Account', 'Phones & apps', 'Appearance', 'Files']);
  expect(gear.getAttribute('aria-current')).toBe('page');
  expect(nav.querySelector('[aria-current]')).toBeNull();
  location.hash = '/settings/files';
  expect(await screen.findByRole('checkbox', { name: 'Open files in a new tab' })).toBeTruthy();
}, 15000);

it('sends the old Account and Appearance addresses to their Settings section', async () => {
  const { App } = await import('./App');
  for (const [old, section] of [['account', 'Account'], ['appearance', 'Appearance']]) {
    history.replaceState(null, '', `/#/${old}`);
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
      return Response.json(url.startsWith('/api/drive/workspaces') || url.startsWith('/api/devices') ? [] : {});
    }));
    render(<App />);
    const tabs = await screen.findByRole('navigation', { name: 'Settings sections' });
    expect(within(tabs).getByRole('link', { name: section }).getAttribute('aria-current')).toBe('page');
    expect(location.hash).toBe(`#/settings/${old}`);
    cleanup();
  }
});

it('lists My files in the sidebar when the first page is Settings', async () => {
  const { App } = await import('./App');
  history.replaceState(null, '', '/#/settings/files');
  const mine = { id: 'p1', name: 'My files', role: 'manager', kind: 'personal', quota: 0, used: 0, trash_days: 0, keep_versions: 0, editors_share: false };
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
    if (url.startsWith('/api/drive/workspaces')) return Response.json([mine]);
    return Response.json({});
  }));
  render(<App />);
  const nav = await screen.findByRole('navigation', { name: 'Primary' });
  expect(await within(nav).findByRole('button', { name: 'My files' })).toBeTruthy();
  expect(screen.getByRole('checkbox', { name: 'Open files in a new tab' })).toBeTruthy();
});

// app_name is KY_APP_NAME, the KyRecovery capsule identity ("KyDrive"); the shell shows the brand.
it('names the app from the brand config, never from the app_name setting', async () => {
  const { App } = await import('./App');
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: admin });
    if (url === '/api/settings') return Response.json({ app_name: 'capsule-identity', operated_by_busnes: true });
    return Response.json(url.startsWith('/api/drive/workspaces') ? [] : {});
  }));
  render(<App />);
  await screen.findAllByRole('button', { name: 'Sign out' });
  expect(screen.queryByText('capsule-identity')).toBeNull();
  expect(screen.getAllByText(names.drive).length).toBeGreaterThan(0);
  fireEvent.click(screen.getAllByRole('button', { name: `© ${new Date().getFullYear()} · MIT License` })[0]);
  expect(within(screen.getByRole('dialog')).getByText(brandLine(true))).toBeTruthy();
});

it('shows unavailable, not the signed-in page, when the session cannot be read right after sign-in', async () => {
  const { App } = await import('./App');
  let signedIn = false;
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return signedIn
      ? Response.json({ error: 'KyDrive is temporarily unavailable; try again', code: 'unavailable' }, { status: 503 })
      : Response.json({ authenticated: false });
    if (url.startsWith('/api/settings')) return Response.json({ app_name: 'Test Server' });
    return Response.json({});
  }));
  render(<App />);
  const signIn = await screen.findByRole('button', { name: 'Fake sign in' });
  signedIn = true;
  fireEvent.click(signIn);
  expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
  expect(screen.queryByRole('button', { name: 'Sign out' })).toBeNull();
  expect(screen.queryByRole('button', { name: 'Server settings' })).toBeNull();
});

it('shows an export-only sign-in the page to download its files, whatever the address, and loads nothing else', async () => {
  const { App } = await import('./App');
  let ended = false;
  const other: string[] = [];
  for (const address of ['/', '/#/settings/devices', '/#/s/abc']) {
    ended = false;
    history.replaceState(null, '', address);
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/auth/me') return Response.json(ended ? { authenticated: false } : { authenticated: true, user: { ...admin, role: 'user' }, export_only: true });
      if (url === '/api/export/workspaces') return Response.json([]);
      if (url === '/api/auth/logout') { ended = true; return Response.json({}); }
      if (url.startsWith('/api/settings')) return Response.json({ sso_required: true, sso_enabled: true, keyring_issuer: 'https://id.example' });
      other.push(url);
      return Response.json([]);
    }));
    render(<App />);
    expect(await screen.findByRole('heading', { name: 'Download your files' }), address).toBeTruthy();
    expect(await screen.findByText('There are no files to download.')).toBeTruthy();
    expect(screen.queryByRole('navigation')).toBeNull();
    expect(other).toEqual([]);
    fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    expect(await screen.findByRole('heading', { name: 'Signed out' })).toBeTruthy();
    cleanup();
  }
});

it('shows a sign-out of another tab, signs in only when asked, and forgets it with the next sign-in', async () => {
  vi.spyOn(keyring, 'clearKeyring').mockResolvedValue(undefined);
  const start = vi.spyOn(keyring, 'startSignIn').mockResolvedValue(undefined);
  const { App } = await import('./App');
  let ended = false, exporting = true;
  const asked: string[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    asked.push(url);
    if (url === '/api/auth/me') return Response.json(ended ? { authenticated: false } : { authenticated: true, user: { ...admin, role: 'user' }, export_only: exporting });
    if (url === '/api/export/workspaces') return Response.json([]);
    if (url.startsWith('/api/settings')) return Response.json({ sso_required: true, sso_enabled: true, keyring_issuer: 'https://id.example' });
    return Response.json([]);
  }));
  render(<App />);
  await screen.findByText('There are no files to download.');
  ended = true;
  markSignedOut();
  document.dispatchEvent(new Event('visibilitychange'));
  expect(await screen.findByRole('heading', { name: 'Signed out' })).toBeTruthy();
  expect(asked).not.toContain('/api/auth/logout');
  expect(start).not.toHaveBeenCalled();
  expect(signedOut()).not.toBeNull();
  fireEvent.click(screen.getByRole('button', { name: 'Sign in again' }));
  expect(start).toHaveBeenCalledTimes(1);
  cleanup();
  ended = false;
  render(<App />);
  await screen.findByText('There are no files to download.');
  expect(signedOut()).toBeNull();
});

it('leaves the mark of a sign-out before the server ends the sign-in, and a new one after it', async () => {
  vi.spyOn(keyring, 'clearKeyring').mockResolvedValue(undefined);
  const { App } = await import('./App');
  let before: string | null = null;
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: { ...admin, role: 'user' }, export_only: true });
    if (url === '/api/auth/logout') { before = signedOut(); return Response.json({}); }
    if (url.startsWith('/api/settings')) return Response.json({ sso_required: true, sso_enabled: true });
    return Response.json([]);
  }));
  render(<App />);
  await screen.findByText('There are no files to download.');
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  await screen.findByRole('heading', { name: 'Signed out' });
  expect(before).not.toBeNull();
  expect(signedOut()).not.toBeNull();
  expect(signedOut()).not.toBe(before);
});

it('says the organization is not active, keeps the browser key, and signs out only when asked', async () => {
  const clear = vi.spyOn(keyring, 'clearKeyring').mockResolvedValue(undefined);
  const { App } = await import('./App');
  let ended = false, failing = true;
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url === '/api/auth/me') return Response.json({ error: 'KyDrive is not active for your organization', code: 'org_not_active' }, { status: 403 });
    if (url === '/api/auth/logout') { ended = !failing; return Response.json({}, { status: failing ? 503 : 200 }); }
    if (url.startsWith('/api/settings')) return Response.json({ sso_required: true, sso_enabled: true, keyring_issuer: 'https://id.example' });
    throw new Error(`Unexpected request ${url}`);
  }));
  render(<App />);
  expect(await screen.findByRole('heading', { name: `${names.drive} isn’t active for your organization` })).toBeTruthy();
  expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
  expect(clear).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  expect((await screen.findByRole('alert')).textContent).toContain('still signed in');
  failing = false;
  fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
  expect(await screen.findByRole('heading', { name: 'Signed out' })).toBeTruthy();
  expect(ended).toBe(true);
  expect(clear).toHaveBeenCalled();
  clear.mockRestore();
});

it('recovers a sign-out from a lost CSRF cookie through /api/auth/me, and never fakes one', async () => {
  const { App } = await import('./App');
  for (const c of [
    { name: 'CSRF cookie lost, session live', after: { authenticated: true, user: admin }, retry: 200, signedOut: true, logouts: 2 },
    { name: 'session already ended', after: { authenticated: false }, retry: 200, signedOut: true, logouts: 1 },
    { name: 'still refused', after: { authenticated: true, user: admin }, retry: 503, signedOut: false, logouts: 2 },
  ]) {
    let signedIn = true;
    const logouts: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/auth/logout') {
        logouts.push(new Headers(init?.headers).get('X-CSRF-Token') ?? '');
        return logouts.length === 1 ? Response.json({ error: 'Invalid CSRF token' }, { status: 403 }) : new Response('{}', { status: c.retry });
      }
      if (url === '/api/auth/me') return Response.json(signedIn ? { authenticated: true, user: admin } : c.after);
      return Response.json(url.startsWith('/api/drive/workspaces') ? [] : {});
    }));
    render(<App />);
    const out = (await screen.findAllByRole('button', { name: 'Sign out' }))[0];
    signedIn = false;
    fireEvent.click(out);
    if (c.signedOut) expect(await screen.findByRole('button', { name: 'Fake sign in' }), c.name).toBeTruthy();
    else expect((await screen.findByRole('alert')).textContent, c.name).toContain('still signed in');
    expect(logouts.length, c.name).toBe(c.logouts);
    cleanup();
  }
});
