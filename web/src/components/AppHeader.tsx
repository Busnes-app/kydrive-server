import React, { useEffect, useRef, useState } from 'react';
import { Activity, Archive, Folder, FolderCog, FolderPlus, LogOut, Server, Users } from 'lucide-react';
import { SHARED_WITH_ME, bytes } from '../pages/drive/client';
import type { Workspace } from '../pages/Drive';
import mitLicenseText from '../mit.txt?raw';
import { appMark } from '../ky-ui/appmarks.js';
import { SettingsMenu } from './SettingsMenu';
import { CodeNoticeContext, LegalFooter } from './LegalFooter';
import { names, brandLine, profile } from '../brand';

function revealNavItem(row: HTMLElement, item: Element) {
  if (row.scrollWidth <= row.clientWidth) return;
  const r = row.getBoundingClientRect(), i = item.getBoundingClientRect();
  // Include the shared 2px focus outline and its 2px offset without scrolling the page.
  if (i.left < r.left + 4) row.scrollLeft -= r.left + 4 - i.left;
  else if (i.right > r.right - 4) row.scrollLeft += i.right - r.right + 4;
}

interface AppHeaderProps {
  appName: string;
  /** The install is operated by busnes.app LLC (KY_OPERATED_BY_BUSNES). */
  operated?: boolean;
  activeTab: string;
  onTabChange: (tab: string) => void;
  user: { display_name: string; username: string; role: string };
  onLogout: () => void;
  workspaces: Workspace[];
  selectedWorkspace: string;
  onWorkspaceSelect: (id: string) => void;
  /** Folders that people share with this account, and the way to make one. */
  folders?: { id: string; name: string }[];
  onNewFolder?: () => void;
  version?: string;
  apps?: SuiteApp[];
  children?: React.ReactNode;
}

export type SuiteApp = { id: string; name: string; url: string };

/** Links to the other suite apps from `/api/suite/apps`; nothing when the list is empty. */
export function AppRail({ apps }: { apps: SuiteApp[] }) {
  if (!apps.length) return null;
  return <nav className="ky-app-rail" aria-label="Apps">
    <p className="ky-app-rail-label" aria-hidden="true">Apps</p>
    <ul>{apps.map(a => <li key={a.id}>
      <a href={a.url} title={a.name} aria-label={a.name} aria-current={a.id === 'kydrive' ? 'page' : undefined}>
        <img src={appMark(a.id)} width={24} height={24} alt="" />
      </a>
    </li>)}</ul>
  </nav>;
}

type NavItem = { id: string; label: string; icon: typeof Folder };
const adminItems: NavItem[] = [
  { id: 'workspaces', label: 'Workspaces', icon: FolderCog },
  { id: 'activity', label: 'Activity', icon: Activity },
  { id: 'backup', label: 'Backup & recovery', icon: Archive },
  { id: 'server-settings', label: 'Server settings', icon: Server },
];

// A light track with an accent fill sized to the share used, so near-empty storage reads as empty.
export function StorageBar({ used, quota }: { used: number; quota: number }) {
  const percent = quota > 0 ? Math.min(100, Math.max(0, used / quota * 100)) : 0;
  return <div className="storage-bar" role="meter" aria-label="Storage used" aria-valuemin={0} aria-valuemax={quota} aria-valuenow={Math.min(used, quota)} aria-valuetext={`${bytes(used)} of ${bytes(quota)} used`}>
    <span className="storage-bar-fill" style={{ width: `${percent}%` }} />
  </div>;
}

/** The ky-ui app frame: sidebar (a sticky header on phones) around the page in `children`. */
export const AppHeader: React.FC<AppHeaderProps> = ({ appName, operated = false, activeTab, onTabChange, user, onLogout, workspaces, selectedWorkspace, onWorkspaceSelect, folders = [], onNewFolder, version, apps = [], children }) => {
  const navRef = useRef<HTMLElement>(null);
  const aboutRef = useRef<HTMLDialogElement>(null);
  const [aboutOpen, setAboutOpen] = useState(false);
  const [codeNotice, setCodeNotice] = useState(false);
  const year = new Date().getFullYear();
  const name = appName || names.drive;
  const role = user.role === 'admin' ? 'Administrator' : profile === 'krotri' ? null : 'Everyday account';
  // Never the same word twice: a display name that repeats the role shows the username instead.
  const shownName = user.display_name && (!role || user.display_name.toLowerCase() !== role.toLowerCase()) ? user.display_name : user.username;
  const personal = workspaces.find(w => w.kind === 'personal');
  // Phones scroll the navigation as one row: keep the current destination in view. Only the
  // row scrolls; scrollIntoView would also move the page.
  useEffect(() => {
    const row = navRef.current, cur = row?.querySelector('[aria-current="page"]');
    if (row && cur) revealNavItem(row, cur);
  }, [activeTab, selectedWorkspace]);
  useEffect(() => {
    const d = aboutRef.current;
    // jsdom lacks showModal; opening by attribute keeps the dialog reachable in unit tests.
    if (aboutOpen && d && !d.open) { if (typeof d.showModal === 'function') d.showModal(); else d.setAttribute('open', ''); }
  }, [aboutOpen]);

  // Closing the native dialog first returns focus to the licence button.
  const closeAbout = () => { const d = aboutRef.current; if (d?.open && typeof d.close === 'function') d.close(); setAboutOpen(false); };
  const item = (id: string, label: string, Icon: typeof Folder, current: boolean, onClick: () => void) =>
    <button key={id} type="button" className="ky-nav-item" aria-current={current ? 'page' : undefined} onClick={onClick}>
      <Icon aria-hidden="true" /><span>{label}</span>
    </button>;
  const drive = (id: string) => activeTab === 'drive' && selectedWorkspace === id;
  const tabs = (items: NavItem[]) => items.map(({ id, label, icon }) => item(id, label, icon, activeTab === id, () => onTabChange(id)));
  const storage = personal && personal.quota > 0 && <div className="sidebar-storage">
    <StorageBar used={personal.used} quota={personal.quota} />
    <p>{bytes(personal.used)} of {bytes(personal.quota)} used</p>
  </div>;
  // Personal settings sit behind the gear, in the footer and the phone header, not in the navigation:
  // it opens a menu of the Settings sections. Each placement names its own menu.
  const section = activeTab.startsWith('settings/') ? activeTab.slice('settings/'.length) : undefined;
  const actions = (menuId: string) => <>
    <SettingsMenu id={menuId} section={section} />
    <button type="button" className="ky-icon-button" aria-label="Sign out" title="Sign out" onClick={onLogout}><LogOut aria-hidden="true" /></button>
  </>;
  const licence = <button type="button" className="ky-license-link" onClick={() => setAboutOpen(true)}>
    &copy; {year} &middot; MIT License
  </button>;

  return (
    <div className="ky-app">
      <header className="ky-sidebar">
        <div className="ky-mobile-head">
          <div className="ky-brand">
            <img className="brand-mark" src="/app-icon.png" width={28} height={28} alt="" />
            <span>{name}</span>
          </div>
          <div className="ky-mobile-actions">{actions('ky-settings-menu-phone')}</div>
        </div>
        <nav ref={navRef} className="ky-nav" aria-label="Primary" onFocusCapture={e => {
          if (e.target instanceof HTMLButtonElement) revealNavItem(e.currentTarget, e.target);
        }}>
          <p className="ky-nav-section">Personal</p>
          {workspaces.filter(w => w.kind === 'personal').map(w => item(w.id, 'My files', Folder, drive(w.id), () => onWorkspaceSelect(w.id)))}
          {item(SHARED_WITH_ME, 'Shared with me', Users, drive(SHARED_WITH_ME), () => onWorkspaceSelect(SHARED_WITH_ME))}
          {(folders.length > 0 || onNewFolder) && <p className="ky-nav-section">Shared folders</p>}
          {folders.map(f => item(f.id, f.name, Folder, drive(f.id), () => onWorkspaceSelect(f.id)))}
          {onNewFolder && item('new-shared-folder', 'New shared folder', FolderPlus, false, onNewFolder)}
          {workspaces.some(w => w.kind === 'shared') && <p className="ky-nav-section">Shared workspaces</p>}
          {workspaces.filter(w => w.kind === 'shared').map(w => item(w.id, w.name, Folder, drive(w.id), () => onWorkspaceSelect(w.id)))}
          {user.role === 'admin' && <><p className="ky-nav-section">Administration</p>{tabs(adminItems)}</>}
        </nav>
        <div className="ky-sidebar-foot">
          <AppRail apps={apps} />
          {storage}
          <div className="ky-user">
            <div className="ky-user-copy">
              <p className="ky-user-name">{shownName}</p>
              {role && <p className="ky-user-role">{role}</p>}
            </div>
            <div className="ky-user-actions">{actions('ky-settings-menu')}</div>
          </div>
          <footer>{licence}</footer>
        </div>
      </header>
      <main className="ky-content">
        <CodeNoticeContext.Provider value={setCodeNotice}>{children}</CodeNoticeContext.Provider>
        <footer className="ky-content-foot"><AppRail apps={apps} />{storage}{licence}</footer>
        <LegalFooter notice={codeNotice} />
      </main>
      {aboutOpen && <dialog ref={aboutRef} className="ky-about" aria-label={`About ${name}`} {...{ closedby: 'any' }} onClose={() => setAboutOpen(false)}>
        <div className="ky-about-head">
          <div>
            <h2 className="ky-about-name">{name}{version && <span className="ky-about-version">v{version}</span>}</h2>
            <p className="ky-about-meta">{brandLine(operated)}</p>
            <p className="ky-about-meta">&copy; {year} &middot; Licensed under the MIT License</p>
          </div>
          <button type="button" className="ky-about-close" onClick={closeAbout}>Close</button>
        </div>
        <textarea className="ky-about-license" readOnly aria-label="MIT License" value={mitLicenseText} />
      </dialog>}
    </div>
  );
};
