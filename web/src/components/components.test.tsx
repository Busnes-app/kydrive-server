import { afterEach, describe, expect, it, vi } from 'vitest';
import { brandLine, names } from '../brand';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Menu } from './Menu';
import { AppHeader, StorageBar } from './AppHeader';
import { auditLabel } from '../pages/auditLabels';
import { useConfirm } from './Dialog';
import { relative, toDate } from './time';
import { When } from './When';
import { Versions } from '../pages/drive/Versions';
import { FileIcon } from '../pages/drive/FileIcon';
import { Login } from '../pages/Login';

afterEach(() => { cleanup(); vi.useRealTimers(); });

describe('Menu', () => {
  it('closes after an action, runs it and returns focus to the button', async () => {
    const rename = vi.fn();
    render(<Menu label="Actions for a.docx" items={[{ label: 'Rename', onSelect: rename }, { label: 'Version history', onSelect: () => {} }]} />);
    const button = screen.getByRole('button', { name: 'Actions for a.docx' });
    fireEvent.click(button);
    expect(button.getAttribute('aria-expanded')).toBe('true');
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Rename' }));
    expect(rename).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
    expect(button.getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(button);
  });

  it('opens on the first item from the keyboard, moves with the arrows and closes on Escape or a click outside', async () => {
    render(<><Menu label="More" items={[{ label: 'One', onSelect: () => {} }, 'separator', { label: 'Two', href: '/two' }]} /><p>Outside</p></>);
    const button = screen.getByRole('button', { name: 'More' });
    button.focus();
    fireEvent.keyDown(button, { key: 'ArrowDown' });
    expect(screen.getByRole('menu', { name: 'More' })).toBeTruthy();
    await waitFor(() => expect(document.activeElement?.textContent).toBe('One'));
    fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' });
    await waitFor(() => expect(document.activeElement?.textContent).toBe('Two'));
    expect(document.activeElement?.getAttribute('href')).toBe('/two');
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
    expect(document.activeElement).toBe(button);
    fireEvent.click(button);
    await screen.findByRole('menu');
    fireEvent.pointerDown(screen.getByText('Outside'));
    fireEvent.mouseDown(screen.getByText('Outside'));
    fireEvent.click(screen.getByText('Outside'));
    await waitFor(() => expect(screen.queryByRole('menu')).toBeNull());
  });
});

describe('useConfirm', () => {
  function Ask({ onAnswer }: { onAnswer: (ok: boolean) => void }) {
    const [confirm, node] = useConfirm();
    return <><button onClick={() => void confirm({ title: 'Delete it?', body: 'Gone for good.', confirm: 'Delete', danger: true }).then(onAnswer)}>Start</button>{node}</>;
  }
  it('resolves true only on the confirm button and styles it as danger', async () => {
    const answers: boolean[] = [];
    render(<Ask onAnswer={ok => answers.push(ok)} />);
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    const dialog = screen.getByRole('dialog', { name: 'Delete it?' });
    expect(within(dialog).getByRole('button', { name: 'Delete' }).className).toBe('btn-danger');
    await act(async () => { fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' })); });
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    await act(async () => { fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Close' })); });
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    await act(async () => { fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete' })); });
    expect(answers).toEqual([false, false, true]);
    expect(screen.queryByRole('dialog')).toBeNull();
  });
});

describe('dates', () => {
  it('reads RFC 3339 with nanoseconds and Unix seconds', () => {
    expect(toDate('2026-10-21T02:19:28.441150584Z')?.toISOString()).toBe('2026-10-21T02:19:28.441Z');
    expect(toDate(1760000000)?.getTime()).toBe(1760000000000);
    expect(toDate('not a date')).toBeNull();
  });
  it('says how long ago in words', () => {
    const now = new Date('2026-10-21T12:00:00Z');
    expect(relative(new Date('2026-10-21T11:59:30Z'), now)).toBe('just now');
    expect(relative(new Date('2026-10-21T11:55:00Z'), now)).toBe('5 minutes ago');
    expect(relative(new Date('2026-10-20T12:00:00Z'), now)).toBe('yesterday');
    expect(relative(new Date('2026-10-24T12:00:00Z'), now)).toBe('in 3 days');
  });
  it('shows local time and keeps the exact instant in dateTime', () => {
    const { container } = render(<When value="2026-10-21T02:19:28.441150584Z" />);
    const time = container.querySelector('time')!;
    expect(time.getAttribute('dateTime')).toBe('2026-10-21T02:19:28.441Z');
    expect(time.textContent).not.toContain('T02:19');
    expect(time.textContent).toMatch(/2026.*·/);
  });
});

describe('Versions', () => {
  const file = { id: 'f1', name: 'Launch plan.docx', parent: '', revision: 2, size: 2, trashed: false };
  const versions = [{ revision: 1, size: 1200, created: '2026-10-21T02:57:45.140930121Z' }, { revision: 2, size: 25395, created: '2026-10-21T02:58:24.244592230Z' }];
  it('lists newest first in local time, marks the current one and restores only older ones', () => {
    const restore = vi.fn(), remove = vi.fn();
    render(<Versions file={file} versions={versions} busy={false} canRestore canDelete onRestore={restore} onDelete={remove} onClose={() => {}} />);
    const dialog = screen.getByRole('dialog', { name: 'Version history' });
    expect(dialog.textContent).not.toMatch(/\d{2}:\d{2}:\d{2}\.\d+Z/);
    const rows = within(dialog).getAllByRole('row').slice(1);
    expect(rows[0].textContent).toContain('Version 2');
    expect(rows[0].textContent).toContain('Current');
    expect(within(rows[0]).queryByRole('button')).toBeNull();
    fireEvent.click(within(rows[1]).getByRole('button', { name: 'Restore' }));
    expect(restore).toHaveBeenCalledWith(versions[0]);
    expect(within(rows[1]).getByRole('button', { name: 'Delete' }).className).toContain('btn-danger-quiet');
  });
});

describe('FileIcon for documents', () => {
  it('shows a type icon for .docx and .csv instead of a blank thumbnail', () => {
    for (const name of ['Launch plan.docx', 'Q4 budget.csv', 'Deck.pptx', 'Brand guide.pdf']) {
      const { container } = render(<FileIcon file={{ name }} />);
      expect(container.querySelector('img')).toBeNull();
      expect(container.querySelector('svg.drive-file-icon')).not.toBeNull();
      cleanup();
    }
  });
});

describe('AppHeader licence footer', () => {
  const header = (version?: string) => render(<AppHeader appName="KyDrive" activeTab="drive" onTabChange={() => {}}
    user={{ display_name: 'Ada', username: 'ada', role: 'user' }} onLogout={() => {}} workspaces={[]}
    selectedWorkspace="" onWorkspaceSelect={() => {}} version={version} />);

  it('ends the main column with the legal footer', () => {
    const { container } = header();
    expect(container.querySelector('.ky-app > .ky-content > .ky-legal-footer:last-child')).not.toBeNull();
  });

  it('opens the MIT licence with the server version', () => {
    header('1.2.3');
    // The sidebar foot and, on phones, the end of the page carry the same licence line.
    const licences = screen.getAllByRole('button', { name: `© ${new Date().getFullYear()} · MIT License` });
    expect(licences.map(b => b.closest('footer')?.className ?? '')).toEqual(['', 'ky-content-foot']);
    fireEvent.click(licences[0]);
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByText('KyDrive')).toBeTruthy();
    expect(within(dialog).getByText('v1.2.3')).toBeTruthy();
    // A self-hosted install is not operated by busnes.app LLC, so About says only this.
    expect(within(dialog).getByText('Built on Ky Technologies.')).toBeTruthy();
    expect(within(dialog).queryByText(/busnes\.app LLC/)).toBeNull();
    const text = (within(dialog).getByRole('textbox', { name: 'MIT License' }) as HTMLTextAreaElement).value;
    expect(text).toMatch(/^MIT License\n\nCopyright \(c\) \d{4} Busnes\.app/);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Close' }));
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('shows no badge without a version', () => {
    header();
    fireEvent.click(screen.getAllByRole('button', { name: /MIT License/ })[0]);
    expect(within(screen.getByRole('dialog')).queryByText(/^v\d/)).toBeNull();
  });

  it('closes with the outlined Close button, not an icon', () => {
    header('1.2.3');
    fireEvent.click(screen.getAllByRole('button', { name: /MIT License/ })[0]);
    expect(within(screen.getByRole('dialog')).getByRole('button', { name: 'Close' }).className).toBe('ky-about-close');
  });

  it('shows the name over the role, never the same word twice, with icon-only Settings and Sign out', () => {
    render(<AppHeader appName="KyDrive" activeTab="drive" onTabChange={() => {}}
      user={{ display_name: 'Administrator', username: 'admin', role: 'admin' }} onLogout={() => {}}
      workspaces={[{ id: 'p', name: 'My files', role: 'manager', kind: 'personal', quota: 1024, used: 512, trash_days: 0, keep_versions: 0, editors_share: false }]}
      selectedWorkspace="p" onWorkspaceSelect={() => {}} />);
    expect(document.querySelector('.ky-user-name')?.textContent).toBe('admin');
    expect(document.querySelector('.ky-user-role')?.textContent).toBe('Administrator');
    // The phone header's and the sidebar's: icon buttons named by aria-label and title, no visible words.
    for (const name of ['Settings', 'Sign out']) {
      const buttons = screen.getAllByRole('button', { name });
      expect(buttons.map(b => [b.className, b.getAttribute('title'), b.textContent])).toEqual([['ky-icon-button', name, ''], ['ky-icon-button', name, '']]);
    }
    expect(document.querySelectorAll('.ky-mobile-actions .ky-icon-button, .ky-user-actions .ky-icon-button')).toHaveLength(4);
    // Each gear opens its own menu.
    expect(screen.getAllByRole('button', { name: 'Settings' }).map(b => b.getAttribute('aria-controls'))).toEqual(['ky-settings-menu-phone', 'ky-settings-menu']);
    expect(screen.getByRole('button', { name: 'Server settings' })).toBeTruthy();
    expect(screen.queryByText('Preferences')).toBeNull();
    expect(screen.getByText('Administration', { selector: '.ky-nav-section' })).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'Administration' })).toBeNull();
    // Storage sits in the sidebar foot, and closes the page on phones.
    expect(screen.getAllByRole('meter', { name: 'Storage used' })).toHaveLength(2);
    expect(screen.getAllByText('512 B of 1.0 KiB used')).toHaveLength(2);
  });
});

describe('AppHeader app rail', () => {
  const header = (apps?: { id: string; name: string; url: string }[]) => render(<AppHeader appName="KyDrive" activeTab="drive" onTabChange={() => {}}
    user={{ display_name: 'Ada', username: 'ada', role: 'user' }} onLogout={() => {}} workspaces={[]}
    selectedWorkspace="" onWorkspaceSelect={() => {}} apps={apps} />);

  it('links each suite app as given, marks KyDrive current, at the top of both foots', () => {
    header([
      { id: 'kypost', name: 'KyPost', url: 'https://mail.example.com/api/auth/oidc/login' },
      { id: 'kydrive', name: 'KyDrive', url: 'https://drive.example.com/api/sso/kysignon/login' },
      { id: 'unknown-app', name: 'Other', url: 'https://other.example.com/' },
    ]);
    const rails = screen.getAllByRole('navigation', { name: 'Apps' });
    expect(rails.map(r => r.parentElement?.className)).toEqual(['ky-sidebar-foot', 'ky-content-foot']);
    rails.forEach(r => expect(r.parentElement?.firstElementChild).toBe(r));
    const links = within(rails[0]).getAllByRole('link');
    expect(links.map(a => [a.getAttribute('aria-label'), a.getAttribute('title'), a.getAttribute('href'), a.getAttribute('aria-current')])).toEqual([
      ['KyPost', 'KyPost', 'https://mail.example.com/api/auth/oidc/login', null],
      ['KyDrive', 'KyDrive', 'https://drive.example.com/api/sso/kysignon/login', 'page'],
      ['Other', 'Other', 'https://other.example.com/', null],
    ]);
    links.forEach(a => {
      expect(a.getAttribute('target')).toBeNull();
      expect(a.querySelector('img')?.getAttribute('src')).toMatch(/^data:image\//);
    });
  });

  it('renders no rail when the list is empty', () => {
    header([]);
    expect(screen.queryByRole('navigation', { name: 'Apps' })).toBeNull();
    cleanup();
    header();
    expect(screen.queryByRole('navigation', { name: 'Apps' })).toBeNull();
  });
});

describe('Login', () => {
  it('keeps the original password form when single sign-on is not configured', () => {
    vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})));
    const { container, rerender } = render(<Login appName="KyDrive" onSuccess={() => {}} />);
    expect(screen.getByRole('button', { name: 'Sign in' }).querySelector('svg')).toBeTruthy();
    expect(screen.getByLabelText('Username')).toBeTruthy();
    expect(screen.getByLabelText('Password')).toBeTruthy();
    expect(screen.queryByLabelText('Email address')).toBeNull();
    expect(container.querySelector('.ky-auth-divider')).toBeNull();
    rerender(<Login appName="KyDrive" sso onSuccess={() => {}} />);
    expect(screen.getByLabelText('Password')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Continue with single sign-on' }).getAttribute('href')).toBe('/api/sso/kysignon/login');
    rerender(<Login appName="KyDrive" sso domainRouting onSuccess={() => {}} />);
    expect(screen.getByLabelText('Email address')).toBeTruthy();
    expect(screen.queryByLabelText('Password')).toBeNull();
    vi.unstubAllGlobals();
  });

  it('ends with the brand line, naming busnes.app LLC only where it operates the install', () => {
    vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})));
    const { container, rerender } = render(<Login appName={names.drive} onSuccess={() => {}} />);
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe(names.drive);
    const legal = () => container.querySelector('.ky-auth-body > :last-child');
    expect(legal()?.className).toBe('ky-auth-legal');
    expect(legal()?.textContent).toBe(brandLine(false));
    rerender(<Login appName={names.drive} operated onSuccess={() => {}} />);
    expect(legal()?.textContent).toBe(brandLine(true));
    vi.unstubAllGlobals();
  });
});

describe('StorageBar', () => {
  it('fills to the share used, so near-empty storage reads as empty', () => {
    const fill = (used: number, quota: number) => {
      const { container } = render(<StorageBar used={used} quota={quota} />);
      const width = (container.querySelector('.storage-bar-fill') as HTMLElement).style.width;
      cleanup();
      return width;
    };
    expect(fill(506, 10 * 1024 ** 3)).toMatch(/^0\.0+\d*%$|^4\.\d+e-\d+%$/);
    expect(parseFloat(fill(506, 10 * 1024 ** 3))).toBeLessThan(0.001);
    expect(fill(512, 1024)).toBe('50%');
    expect(fill(2048, 1024)).toBe('100%');
    expect(fill(5, 0)).toBe('0%');
  });
});

describe('auditLabel', () => {
  it('names known actions in sentence case and falls back to the ID', () => {
    expect(auditLabel('file.version_created')).toBe('New version uploaded');
    expect(auditLabel('upload.started')).toBe('Upload started');
    expect(auditLabel('scim.group.replaced')).toBe('Scim group replaced');
  });
});

