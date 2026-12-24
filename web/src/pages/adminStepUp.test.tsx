import { afterEach, expect, it, vi } from 'vitest';
import { useState } from 'react';
import type { ReactNode } from 'react';
import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { DevicePolicySettings } from './Devices';
import { Drive } from './Drive';
import type { Workspace } from './drive/client';
import { DeletedWorkspaces } from './drive/DeletedWorkspaces';
import { GuestLinkSettings } from './GuestLinkSettings';
import { OfficeNetworks } from './OfficeNetworks';
import { Settings, TrashRetention } from './Settings';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers(); sessionStorage.clear(); });

const gone = { id: 'ws1', name: 'Studio', deleted_at: '2026-10-01T10:00:00Z', deleted_by: 'Boss', used: 2048, items: 3 };

const unsaved = /isn't saved yet/;

// A hosted server asks for a fresh confirmation before an administrator's change.
it.each<[string, ReactNode, unknown, string[]]>([
  ['trash', <TrashRetention />, { trash_days: 90 }, ['Save']],
  ['office networks', <OfficeNetworks />, { networks: '', environment: '', exempted: 0 }, ['Save networks']],
  ['computers', <DevicePolicySettings />, { wipe_default: false, wipe_locked: false }, ['Save computers']],
  ['guest links', <GuestLinkSettings />, { enabled: false, max_days: 30 }, ['Save guest links']],
  ['deleted workspaces', <DeletedWorkspaces onRestored={() => {}} />, { purge_days: 90, workspaces: [gone] }, ['Restore', 'Restore workspace']],
])('asks for a confirmation: %s', async (_, page, stored, clicks) => {
  vi.stubGlobal('fetch', vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => (init?.method ?? 'GET') === 'GET'
    ? Response.json(stored)
    : Response.json({ error: "Confirm it's you to continue", code: 'step_up_required', method: 'sso', action: '' }, { status: 403 })));
  render(page);
  for (const name of clicks) fireEvent.click(await screen.findByRole('button', { name }));
  const ask = await screen.findByRole('dialog', { name: "Confirm it's you" });
  fireEvent.click(within(ask).getByRole('button', { name: 'Cancel' }));
  expect((await screen.findByRole('alert')).textContent).toBe('Nothing was changed because you did not confirm it was you.');
});

// The same for the permissions of a workspace, also of an encrypted one that the administrator
// can read (a page of its own). The choice made in the form
// is there again after the confirmation, in that workspace, and only another click sends it.
it.each([['a workspace', undefined], ['an encrypted workspace', 'vault-1']])('asks for a confirmation: permissions of %s', async (_, vault) => {
  const space = (id: string, kind: string) => ({ id, name: id, kind, role: vault ? 'reader' : '', quota: 1 << 30, used: 0, revision: 1, items: 0, trash_days: 0, keep_versions: 0, editors_share: false, ...(vault && { vault: `${vault}-${id}` }) });
  const sent: string[] = [];
  let confirmed = false;
  vi.stubGlobal('location', { pathname: '/', search: '', hash: '#/drive', assign: vi.fn() });
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (init?.method === 'PUT') {
      if (!confirmed) return Response.json({ error: "Confirm it's you to continue", code: 'step_up_required', method: 'sso', action: '' }, { status: 403 });
      sent.push(`${url} ${String(init.body)}`);
      return Response.json({ applied: true });
    }
    if (url.startsWith('/api/drive/workspaces?')) return Response.json([space('w1', 'personal'), space('w2', 'shared'), space('w3', 'shared')]);
    if (url.endsWith('/grants')) return Response.json([{ group_id: 'g1', name: 'Finance', role: 'reader' }]);
    if (url.endsWith('?trash=false')) return Response.json([]);
    if (url === '/api/drive/directory') return Response.json({ groups: [{ id: 'g2', display_name: 'Legal' }] });
    return Response.json(url === '/api/vault/config' && vault ? { enabled: true, witness_key: 'k', origin: 'https://drive.test' } : {});
  }));
  let choose = (_id: string) => {};
  function Page({ first }: { first: string }) {
    const [list, setList] = useState<Workspace[]>([]);
    const [selected, setSelected] = useState(first);
    choose = setSelected;
    return <Drive admin workspaces={list} onWorkspacesChange={setList} selected={selected} onSelectWorkspace={setSelected} openInNewTab={false} userId="u1" />;
  }
  const dialog = async (button: string | RegExp) => fireEvent.click(within(await screen.findByRole('dialog', { name: "Confirm it's you" })).getByRole('button', { name: button }));
  const apply = () => screen.getByRole<HTMLButtonElement>('button', { name: 'Apply permission' });
  const settings = () => screen.findByRole('tab', { name: 'Workspace settings' });
  render(<Page first="w2" />);
  fireEvent.click(await settings());
  fireEvent.click(await screen.findByRole('button', { name: 'Remove access' }));
  await dialog('Cancel');
  await screen.findByText('Nothing was changed because you did not confirm it was you.');
  await screen.findByRole('option', { name: 'Legal' });
  fireEvent.change(screen.getByLabelText('Group'), { target: { value: 'g2' } });
  fireEvent.change(screen.getByLabelText('Access'), { target: { value: 'editor' } });
  await vi.waitFor(() => expect(apply().disabled).toBe(false));
  fireEvent.click(apply());
  await dialog(/^Continue to/);
  expect(location.assign).toHaveBeenCalledOnce();
  cleanup();

  confirmed = true;
  render(<Page first="" />);
  await screen.findByText(unsaved);
  expect((await settings()).getAttribute('aria-selected')).toBe('true');
  await screen.findByRole('option', { name: 'Legal' });
  expect([screen.getByLabelText<HTMLSelectElement>('Group').value, screen.getByLabelText<HTMLSelectElement>('Access').value]).toEqual(['g2', 'editor']);
  expect(sent).toEqual([]);
  expect(sessionStorage.length).toBe(0); // used once
  await vi.waitFor(() => expect(apply().disabled).toBe(false));
  fireEvent.click(apply());
  await vi.waitFor(() => expect(screen.queryByText(unsaved)).toBeNull());
  expect(sent).toEqual(['/api/drive/workspaces/w2/grants/g2 {"role":"editor"}']);
  // Another workspace opens on its files, and so does this one from now on.
  for (const id of ['w3', 'w2']) {
    act(() => choose(id));
    await vi.waitFor(async () => expect((await settings()).getAttribute('aria-selected')).toBe('false'));
  }
});

type Form = { section: string; stored: Record<string, unknown>; edit: () => void; edited: () => boolean; save: string; sent: unknown };
const box = (name: RegExp) => screen.getByRole<HTMLInputElement>('checkbox', { name });
const forms: Form[] = [
  { section: 'Trash', stored: { trash_days: 90 }, save: 'Save', sent: { trash_days: 0 },
    edit: () => fireEvent.change(screen.getByRole('spinbutton'), { target: { value: '0' } }), edited: () => screen.getByRole<HTMLInputElement>('spinbutton').value === '0' },
  { section: 'Office networks', stored: { networks: '', environment: '', exempted: 0 }, save: 'Save networks', sent: { networks: '203.0.113.0/24,198.51.100.7' },
    edit: () => fireEvent.change(screen.getByRole('textbox'), { target: { value: '203.0.113.0/24\n198.51.100.7' } }), edited: () => screen.getByRole<HTMLTextAreaElement>('textbox').value === '203.0.113.0/24\n198.51.100.7' },
  { section: 'Computers', stored: { wipe_default: false, wipe_locked: false }, save: 'Save computers', sent: { wipe_default: false, wipe_locked: true },
    edit: () => fireEvent.click(box(/cannot change/)), edited: () => box(/cannot change/).checked },
  { section: 'Guest links', stored: { enabled: false, max_days: 30 }, save: 'Save guest links', sent: { enabled: true, max_days: 30 },
    edit: () => fireEvent.click(box(/Allow guest links/)), edited: () => box(/Allow guest links/).checked },
];

// The confirmation leaves the page. Back from it, the section and what was entered are there again,
// marked as not saved, and only another Save sends it.
async function leave(f: Form) {
  const sent: unknown[] = [];
  let confirmed = false;
  vi.stubGlobal('location', { pathname: '/', search: '', hash: '#/server-settings', assign: vi.fn() });
  vi.stubGlobal('fetch', vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
    if ((init?.method ?? 'GET') === 'GET') return Response.json(f.stored);
    if (!confirmed) return Response.json({ error: "Confirm it's you to continue", code: 'step_up_required', method: 'sso', action: '' }, { status: 403 });
    const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
    sent.push(body);
    return Response.json({ ...f.stored, ...body });
  }));
  const open = () => render(<Settings settings={{}} onOpenAppearance={() => {}} />);
  open();
  fireEvent.click(screen.getByRole('tab', { name: f.section }));
  await screen.findByRole('button', { name: f.save });
  f.edit();
  fireEvent.click(screen.getByRole('button', { name: f.save }));
  fireEvent.click(within(await screen.findByRole('dialog', { name: "Confirm it's you" })).getByRole('button', { name: /^Continue to/ }));
  expect(location.assign).toHaveBeenCalledWith('/api/sso/kysignon/login?step_up=1&action=&return=%2F%23%2Fserver-settings');
  cleanup();
  confirmed = true;
  return { open, sent };
}

it.each(forms)('keeps what was entered during the confirmation: $section', async f => {
  const { open, sent } = await leave(f);
  open();
  await screen.findByText(unsaved);
  expect(screen.getByRole('tab', { selected: true }).textContent).toBe(f.section);
  expect(f.edited()).toBe(true);
  expect(sent).toEqual([]);
  expect(sessionStorage.length).toBe(0); // used once
  fireEvent.click(screen.getByRole('button', { name: f.save }));
  await vi.waitFor(() => expect(screen.queryByText(unsaved)).toBeNull());
  expect(sent).toEqual([f.sent]);
});

it('forgets what was entered long ago', async () => {
  const f = forms[1];
  const { open } = await leave(f);
  vi.useFakeTimers({ toFake: ['Date'], now: Date.now() + 16 * 60_000 });
  open();
  expect(screen.getByRole('tab', { selected: true }).textContent).toBe('Trash');
  fireEvent.click(screen.getByRole('tab', { name: f.section }));
  await screen.findByRole('button', { name: f.save });
  expect(f.edited()).toBe(false);
  expect(screen.queryByText(unsaved)).toBeNull();
});

it('forgets it when the value is saved without leaving', async () => {
  const f = forms[1];
  const { open } = await leave(f);
  const left = JSON.stringify({ at: Date.now(), value: 'x' });
  open();
  await screen.findByText(unsaved);
  sessionStorage.setItem('kydrive.draft.networks', left); // Back in the browser: the page is still there
  fireEvent.click(screen.getByRole('button', { name: f.save }));
  await vi.waitFor(() => expect(sessionStorage.length).toBe(0));
});
