import { LoginLoader } from './LoginLoader';
import React, { useEffect, useState } from 'react';
import { AppHeader } from './components/AppHeader';
import type { SuiteApp } from './components/AppHeader';
import { Drive } from './pages/Drive';
import type { SharedFolders, Workspace } from './pages/Drive';
import { SharedView } from './pages/drive/SharedView';
import { titleOf } from './vault/people';
import { SHARED_WITH_ME, change, ownFilesRefused, list, workspace } from './pages/drive/client';
import { Login } from './pages/Login';
import { HostedSignIn, SignInNotice } from './pages/HostedSignIn';
import { ExportOnly } from './pages/ExportOnly';
import { forgetSignedOut, markSignedOut, signedOut } from './signedOut';
import { ChangePassword } from './pages/ChangePassword';
import { Backup } from './pages/Backup';

import { Settings } from './pages/Settings';
import { AdminActivity, AdminWorkspaces } from './pages/Admin';
import { PersonalSettings, SETTINGS_SECTIONS } from './pages/PersonalSettings';
import { LinkDevice, hasLinkRequest, takeLinkRequestFromURL } from './pages/LinkDevice';
import './styles/theme.css';
import './ky-ui/tokens.css';
import './ky-ui/navigation.css';
import './ky-ui/appearance.css';
import './ky-ui/appearance-themes.css';
import './ky-ui/shell.css';
import { secureFetch } from './api';
import { dropUploads, lockVaultSession, onDeviceWiped } from './vault/client';
import { UnsavedFiles } from './vault/unsaved';
import { finishForgetting } from './vault/stored';
import { clearKeyring, endKeyring, keyringScope, purgeEarlierKey, setKeyringScope } from './vault/keyring';
import { forgetDone } from './vault/export';
import { Alert } from './components/Alert';
import { names, profile } from './brand';

const ADMIN_TABS = ['workspaces', 'activity', 'backup', 'server-settings'];
const SETTINGS_TABS = SETTINGS_SECTIONS.map(s => `settings/${s.id}`);
// Pages that became Settings sections keep their old addresses.
const MOVED: Record<string, string> = { settings: 'settings/account', account: 'settings/account', appearance: 'settings/appearance' };

// Each page is a hash URL (#/drive, #/settings/devices), so links and Back work. Only on `/`:
// device linking (/link) owns its own.
function hashTab(): string | null {
  if (location.pathname !== '/') return null;
  const id = location.hash.replace(/^#\/?/, '');
  if (MOVED[id]) history.replaceState(null, '', `#/${MOVED[id]}`);
  return MOVED[id] ?? (id || null);
}
const go = (tab: string) => { location.hash = `/${tab}`; };

export const App: React.FC = () => {
  const [user, setUser] = useState<DriveUser | null>(null);
  const [notice, setNotice] = useState('');
  const [hostedSignedOut, setHostedSignedOut] = useState(false);
  // The server could not check the session (503 or another failure): not a sign-out.
  const [unavailable, setUnavailable] = useState(false);
  const [paused, setPaused] = useState(false);
  // The organization stopped and this sign-in may only take the person's files out.
  const [exportOnly, setExportOnly] = useState(false);
  const [exportUntil, setExportUntil] = useState('');
  const [loading, setLoading] = useState<boolean>(true);
  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
  const [selectedWorkspace, setSelectedWorkspace] = useState('');
  // The folders people share, once the drive page has listed them.
  const [people, setPeople] = useState<SharedFolders | null>(null);
  const [makingFolder, setMakingFolder] = useState(false);
  // A shared folder a search result opens; dropped when the user goes anywhere else.
  const [chosenTab, setChosenTab] = useState<string | null>(hashTab);
  const [settings, setSettings] = useState<Record<string, unknown> | null>(null);
  const [openInNewTab, setOpenInNewTab] = useState(true);
  const [version, setVersion] = useState('');
  const [apps, setApps] = useState<SuiteApp[]>([]);
  // Idempotent, so StrictMode's second call is harmless.
  const [linking, setLinking] = useState(() => { takeLinkRequestFromURL(); return hasLinkRequest(); });

  useEffect(() => {
    const sync = () => setChosenTab(hashTab());
    window.addEventListener('hashchange', sync);
    return () => window.removeEventListener('hashchange', sync);
  }, []);

  // loadSession reads who is signed in: at start, and after a sign-in, so a server that cannot
  // check the new session shows "unavailable" rather than a signed-in page.
  const loadSession = async () => {
    const mark = signedOut();
    try {
      const authResp = await fetch('/api/auth/me');
      if (!authResp.ok) {
        await purgeEarlierKey(); // an outage makes no key last longer
        // Neither an outage nor an organization that is not active is a sign-out: keep the
        // session and the cached key, and offer a retry.
        const refusal: unknown = authResp.status === 403 ? await authResp.json().catch(() => null) : null;
        if (isRecord(refusal) && refusal.code === 'org_not_active') {
          setPaused(true);
          await loadSettings(); // the public ones: signing out needs the keyring's issuer
          return;
        }
        setUnavailable(true);
        return;
      }
      const a: unknown = await authResp.json();
      if (isRecord(a) && a.authenticated && isDriveUser(a.user)) {
        forgetSignedOut(mark);
        const scope = a.keyring_scope;
        setKeyringScope(Array.isArray(scope) && scope.length === 4 && scope.every(v => typeof v === 'string') ? scope as string[] : null);
        if (keyringScope()) await purgeEarlierKey();
        setExportOnly(a.export_only === true);
        setExportUntil(typeof a.export_until === 'string' ? a.export_until : '');
        setUser(a.user);
        if (typeof a.open_in_new_tab === 'boolean') setOpenInNewTab(a.open_in_new_tab);
        if (typeof a.version === 'string') setVersion(a.version);
        await loadSettings();
      } else if (isRecord(a) && a.authenticated === false) {
        // A session that ended elsewhere (back-channel logout) takes the cached key with it, and what
        // this browser noted of unfinished uploads. Of one that ran out, or ended with a KyIdentity restore, the key stays a week (endKeyring).
        dropUploads();
        // The keys first: the settings never decide about them, nor does a slow answer put this off. A self-hosted browser has none.
        const keys = endKeyring(a.ended, a.key_until).then(purgeEarlierKey).catch(err => console.error('Keyring clean-up failed:', err));
        await loadSettings(true).catch(() => null);
        await keys;
      }
    } catch (err) {
      console.error('Initialization error:', err);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => { void finishForgetting(); void loadSession(); }, []);

  // A wiped browser keeps no key of the account.
  useEffect(() => onDeviceWiped(() => { if (keyringScope()) void clearKeyring(); }), []);

  // A wiped browser keeps no folder's name in the sidebar either, also while the drive is not shown.
  useEffect(() => onDeviceWiped(() => { setMakingFolder(false); setPeople(p => p && { make: false, folders: p.folders.map(f => ({ ...f, name: '' })) }); }), []);

  // The app rail: once per signed-in account. Any failure leaves it hidden.
  useEffect(() => {
    if (!user || user.must_change_password || exportOnly) return;
    let live = true;
    void fetch('/api/suite/apps').then(r => r.ok ? r.json() : null).then((body: unknown) => {
      if (live && isRecord(body) && Array.isArray(body.apps)) setApps(body.apps.filter(isSuiteApp));
    }).catch(() => {});
    return () => { live = false; setApps([]); };
  }, [user?.id, user?.must_change_password, exportOnly]);

  // The sidebar's workspaces come from the drive's own load. A page opened by its address
  // (Settings, an admin page) loads them here, so My files and the storage meter still show.
  const listFor = user && !exportOnly && !user.must_change_password && !linking && (chosenTab ?? 'drive') !== 'drive' ? user.role : null;
  useEffect(() => {
    if (!listFor || workspaces.length) return;
    let live = true;
    void (async () => {
      await change('/api/drive/personal-workspace', 'POST', {}).catch(e => { if (!ownFilesRefused(e)) throw e; });
      const listed = await list(`/api/drive/workspaces${listFor === 'admin' ? '?admin=true' : ''}`, workspace);
      if (live) setWorkspaces(listed);
    })().catch(() => {});
    return () => { live = false; };
  }, [listFor, workspaces.length]);

  // /api/settings returns more fields once authenticated, so re-read it after login.
  const loadSettings = async (signIn = false) => {
    const resp = await fetch(signIn ? '/api/settings?sso_route=1' : '/api/settings');
    if (resp.ok) {
      const s: unknown = await resp.json();
      if (isRecord(s)) { setSettings(s); return s; }
    }
    return null;
  };

  const changeOpenInNewTab = async (value: boolean) => {
    setOpenInNewTab(value);
    const resp = await secureFetch('/api/auth/preferences', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ open_in_new_tab: value }) }).catch(() => null);
    if (!resp?.ok) setOpenInNewTab(!value);
  };

  const handleLogout = async () => {
    // Lock the browser vault first: signing and decryption end with the session.
    await lockVaultSession();
    if (typeof settings?.keyring_issuer === 'string' || keyringScope()) await clearKeyring();
    if (user) await forgetDone(user.id);
    markSignedOut(); // stays when signing out fails: the next sign-in that is seen drops it
    const signOut = async () => (await secureFetch('/api/auth/logout', { method: 'POST' }).catch(() => null))?.ok === true;
    let done = await signOut();
    if (!done) {
      // A lost CSRF cookie would refuse every retry: /api/auth/me sets it again, or says the
      // session already ended. Logout itself is never exempt from the CSRF check.
      const me = await fetch('/api/auth/me').then(r => r.ok ? r.json() as Promise<unknown> : null).catch(() => null);
      if (isRecord(me) && me.authenticated === false) done = true;
      else if (isRecord(me) && me.authenticated) done = await signOut();
    }
    if (!done) {
      setNotice('Sign out failed, so you are still signed in here. Try again.');
      return;
    }
    markSignedOut();
    dropAccount();
  };

  // signedOutElsewhere shows the same page after a sign-out in another tab, which already told the server.
  const signedOutElsewhere = async () => {
    await lockVaultSession();
    if (typeof settings?.keyring_issuer === 'string' || keyringScope()) await clearKeyring();
    dropAccount();
  };

  // Drop everything the previous account loaded; settings may hold admin-only fields.
  const dropAccount = () => {
    setHostedSignedOut(settings?.sso_required === true);
    setNotice('');
    setPaused(false);
    setUser(null);
    setWorkspaces([]);
    setSelectedWorkspace('');
    setPeople(null);
    setMakingFolder(false);
    history.replaceState(null, '', '/');
    setChosenTab(null);
    setSettings(null);
    setOpenInNewTab(true);
    setVersion('');
    void loadSettings(true).catch(() => {});
  };

  if (loading) {
    if (profile !== 'ky') return <LoginLoader />;
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: 'var(--bg)', color: 'var(--ink)' }}>
        Loading {names.drive}...
      </div>
    );
  }

  if (!user && paused) return <SignInNotice title={`${names.drive} isn’t active for your organization`}>
    {notice && <p role="alert">{notice}</p>}
    <p>You stay signed in, and it works again once your organization is active. If its plan ended or it is being deleted, sign out and sign in again to download your files.</p>
    <button type="button" onClick={() => location.reload()}>Try again</button>
    <button type="button" onClick={() => void handleLogout()}>Sign out</button>
  </SignInNotice>;
  if (!user && unavailable) return <SignInNotice title={`${names.drive} is temporarily unavailable`}>
    <button type="button" onClick={() => location.reload()}>Try again</button>
  </SignInNotice>;

  if (!user) {
    if (hostedSignedOut || settings?.sso_required === true) return <HostedSignIn signedOut={hostedSignedOut} issuer={typeof settings?.keyring_issuer === 'string' ? settings.keyring_issuer : ''} />;
    if (!settings) return <SignInNotice title="Couldn’t load sign-in">
      <button type="button" onClick={() => location.reload()}>Try again</button>
    </SignInNotice>;
    return (
      <>
      {notice && <div className="app-notice" style={{ maxWidth: '24rem', margin: '1.5rem auto 0' }}><Alert tone="info">{notice}</Alert></div>}
      <Login
        appName={names.drive}
        sso={settings.sso_enabled === true}
        domainRouting={settings.sso_domain_routing === true}
        onSuccess={() => {
          setNotice('');
          setLoading(true);
          void loadSession();
        }}
      />
      </>
    );
  }

  if (user.must_change_password) {
    return <>{notice && <div className="app-notice"><Alert>{notice}</Alert></div>}<ChangePassword onLogout={handleLogout} onComplete={() => {
      setLoading(true);
      setUser(null);
      setNotice('Password changed. Sign in with your new password.');
      void loadSettings(true).catch(() => {}).finally(() => setLoading(false));
    }} /></>;
  }

  if (exportOnly) return <>{notice && <div className="app-notice"><Alert>{notice}</Alert></div>}<ExportOnly user={user.id} until={exportUntil} onLogout={() => void handleLogout()} onSignedOut={() => void signedOutElsewhere()} /></>;

  // Hosted refuses plaintext content routes and programs; the views then offer only vault actions.
  const hosted = settings?.e2e_only === true;
  if (linking) return <LinkDevice hosted={hosted} onClose={() => setLinking(false)} />;

  const admin = user.role === 'admin';
  const tabs = ['drive', ...(admin ? ADMIN_TABS : []), ...SETTINGS_TABS];
  // An unknown address lands on the drive, or Settings' first section.
  const fallback = chosenTab?.startsWith('settings/') ? SETTINGS_TABS[0] : 'drive';
  const activeTab = chosenTab && tabs.includes(chosenTab) ? chosenTab : fallback;
  const openWorkspace = (id: string) => { setSelectedWorkspace(id); go('drive'); };

  return (
    <AppHeader
      appName={names.drive}
      operated={settings?.operated_by_busnes === true}
      activeTab={activeTab}
      onTabChange={go}
      user={user}
      workspaces={workspaces}
      selectedWorkspace={selectedWorkspace}
      onWorkspaceSelect={openWorkspace}
      folders={people?.folders.map(f => ({ id: f.id, name: titleOf(f) + (f.deleted ? ' (deleted)' : '') }))}
      onNewFolder={people?.make ? () => { setMakingFolder(true); if (selectedWorkspace === SHARED_WITH_ME) setSelectedWorkspace(''); go('drive'); } : undefined}
      onLogout={handleLogout}
      version={version}
      apps={apps}
    >
      {notice && <div className="app-notice"><Alert>{notice}</Alert></div>}
      <UnsavedFiles user={user.id} />
      {activeTab === 'drive' && (selectedWorkspace === SHARED_WITH_ME ? <SharedView user={user.id} openInNewTab={openInNewTab} hosted={hosted} /> : <Drive hosted={hosted} admin={admin} workspaces={workspaces} onWorkspacesChange={setWorkspaces} selected={selectedWorkspace} onSelectWorkspace={setSelectedWorkspace} openInNewTab={openInNewTab} userId={user.id}
        people={people} onPeopleChange={setPeople} makingFolder={makingFolder} onMakingFolder={setMakingFolder} />)}

      {activeTab === 'workspaces' && <AdminWorkspaces workspaces={workspaces} onWorkspacesChange={setWorkspaces} onOpen={openWorkspace} />}
      {activeTab === 'activity' && <AdminActivity />}
      {activeTab === 'backup' && <Backup />}
      {activeTab === 'server-settings' && <Settings settings={settings} onOpenAppearance={() => go('settings/appearance')} />}
      {activeTab.startsWith('settings/') && <PersonalSettings section={activeTab.slice('settings/'.length)} user={user} hosted={hosted}
        openInNewTab={openInNewTab} onOpenInNewTabChange={value => void changeOpenInNewTab(value)} />}
    </AppHeader>
  );
};

interface DriveUser { id: string; username: string; display_name: string; role: string; must_change_password?: boolean; sso_provider?: string }
function isRecord(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
function isSuiteApp(v: unknown): v is SuiteApp { return isRecord(v) && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.url === 'string' && v.url.startsWith('https://'); }
function isDriveUser(v: unknown): v is DriveUser { return isRecord(v) && typeof v.id === 'string' && typeof v.username === 'string' && typeof v.display_name === 'string' && typeof v.role === 'string' && (v.must_change_password === undefined || typeof v.must_change_password === 'boolean'); }
