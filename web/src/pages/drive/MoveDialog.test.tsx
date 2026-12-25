import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MoveDialog } from './MoveDialog';

const workspaces = [
  { id: 'w1', name: 'My files', role: 'manager', kind: 'personal' as const, quota: 1, used: 0, trash_days: 0, keep_versions: 0, editors_share: false },
  { id: 'w2', name: 'Team', role: 'editor', kind: 'shared' as const, quota: 1, used: 0, trash_days: 0, keep_versions: 0, editors_share: false },
  { id: 'w3', name: 'Readonly', role: 'reader', kind: 'shared' as const, quota: 1, used: 0, trash_days: 0, keep_versions: 0, editors_share: false },
];
const file = { id: 'f1', name: 'a.docx', parent: '', revision: 3, size: 1, trashed: false };

afterEach(() => { cleanup(); localStorage.clear(); vi.unstubAllGlobals(); });

describe('MoveDialog', () => {
  it('moves a file into a folder of another workspace', async () => {
    const calls: [string, RequestInit | undefined][] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calls.push([url, init]);
      const body = url.endsWith('/w2/folders') ? [{ id: 'd2', name: 'Reports', parent: '', trashed: false }] : url.endsWith('/w1/folders') ? [] : { ...file, workspace: 'w2', parent: 'd2' };
      return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }));
    const done = vi.fn();
    render(<MoveDialog mode="move" item={{ kind: 'file', file }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={done} />);
    expect(screen.queryByRole('option', { name: 'Readonly' })).toBeNull();
    fireEvent.change(screen.getByLabelText('Workspace'), { target: { value: 'w2' } });
    await screen.findByRole('option', { name: 'Reports' });
    fireEvent.change(screen.getByLabelText('Folder'), { target: { value: 'd2' } });
    fireEvent.click(screen.getByRole('button', { name: 'Move' }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    const [url, init] = calls[calls.length - 1];
    expect(url).toBe('/api/drive/files/f1/location');
    expect(init?.method).toBe('PUT');
    expect(JSON.parse(String(init?.body))).toEqual({ revision: 3, workspace: 'w2', parent: 'd2', name: 'a.docx' });
  });

  it('hides a folder and its descendants as move targets', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify([
      { id: 'a', name: 'A', parent: '', trashed: false },
      { id: 'b', name: 'B', parent: 'a', trashed: false },
      { id: 'c', name: 'C', parent: '', trashed: false },
    ]), { status: 200 })));
    render(<MoveDialog mode="move" item={{ kind: 'folder', folder: { id: 'a', name: 'A', parent: '', trashed: false } }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={() => {}} />);
    await screen.findByRole('option', { name: 'C' });
    expect(screen.queryByRole('option', { name: 'B' })).toBeNull();
    expect(screen.queryByLabelText('Workspace')).toBeNull();
  });

  it('does not offer other workspaces when moving from a non-manager workspace', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('[]', { status: 200 })));
    render(<MoveDialog mode="move" item={{ kind: 'file', file }} workspaceID="w2" workspaces={workspaces} onClose={() => {}} onDone={() => {}} />);
    await screen.findByRole('option', { name: 'Workspace root' });
    expect(screen.queryByLabelText('Workspace')).toBeNull();
    expect(screen.queryByRole('option', { name: 'My files' })).toBeNull();
  });

  it('copies from a read-only workspace into the writable target root', async () => {
    const calls: [string, RequestInit | undefined][] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push([String(input), init]);
      return new Response(String(input).endsWith('/folders') ? '[]' : JSON.stringify(file), { status: 200 });
    }));
    const done = vi.fn();
    render(<MoveDialog mode="copy" item={{ kind: 'file', file: { ...file, parent: 'dX' } }} workspaceID="w3" workspaces={workspaces} onClose={() => {}} onDone={done} />);
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    const [url, init] = calls[calls.length - 1];
    expect(url).toBe('/api/drive/files/f1/copy');
    expect(init?.method).toBe('POST');
    expect(JSON.parse(String(init?.body))).toEqual({ workspace: 'w1', parent: '', name: 'a.docx' });
  });

  const known = (...ids: string[]) => ids.forEach(id => localStorage.setItem(`kydrive-vault-workspace:u1:${id}`, 'v'));
  const asks = () => { const urls: string[] = []; vi.stubGlobal('fetch', vi.fn(async (i: RequestInfo | URL, init?: RequestInit) => { urls.push(`${init?.method ?? 'GET'} ${String(i)}`); return new Response('[]', { status: 200 }); })); return urls; };
  const REFUSED = /knows this workspace as encrypted/;

  it.each(['move', 'copy'] as const)('offers no encrypted workspace to %s a file into, whatever the server says', async (mode) => {
    known('w2');
    const urls = asks(), more = [...workspaces, { ...workspaces[1], id: 'w4', name: 'Sealed', vault: 'v4' }, { ...workspaces[1], id: 'w5', name: 'Open' }];
    render(<MoveDialog mode={mode} user="u1" item={{ kind: 'file', file }} workspaceID="w1" workspaces={more} onClose={() => {}} onDone={() => {}} />);
    expect([...(screen.getByLabelText('Workspace') as HTMLSelectElement).options].map(o => o.text)).toEqual(['My files', 'Open']);
    await waitFor(() => expect(urls).toEqual(['GET /api/drive/workspaces/w1/folders']));
  });

  it.each([
    ['the first it could go to', 'w3', ['w1', 'w2']],
    ['the one it is in', 'w1', ['w1', 'w2']],
  ])('copies nothing and lists no folder where %s is known as encrypted', async (_, from, ids) => {
    known(...ids);
    const urls = asks(), done = vi.fn();
    render(<MoveDialog mode="copy" user="u1" item={{ kind: 'file', file }} workspaceID={from} workspaces={workspaces.map(w => ({ ...w, vault: undefined }))} onClose={() => {}} onDone={done} />);
    if (from === 'w3') known('w3');
    fireEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(await screen.findByText(REFUSED)).toBeTruthy();
    expect(urls.filter(u => !u.includes('/w3/'))).toEqual([]);
    expect(done).not.toHaveBeenCalled();
  });

  it.each(['rename', 'move'] as const)('does not %s in a workspace another tab came to know as encrypted', async (mode) => {
    const urls = asks();
    render(<MoveDialog mode={mode} user="u1" item={{ kind: 'file', file }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={() => {}} />);
    known('w1');
    fireEvent.submit(document.querySelector('form')!);
    expect(await screen.findByText(REFUSED)).toBeTruthy();
    expect(urls.filter(u => !u.startsWith('GET'))).toEqual([]);
  });

  it.each(['w1', 'w2'])('copies nothing once another tab came to know %s, the one it is in or goes to', async (id) => {
    const urls = asks();
    render(<MoveDialog mode="copy" user="u1" item={{ kind: 'file', file }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={() => {}} />);
    fireEvent.change(screen.getByLabelText('Workspace'), { target: { value: 'w2' } });
    known(id);
    fireEvent.submit(document.querySelector('form')!);
    expect(await screen.findByText(REFUSED)).toBeTruthy();
    expect(urls.filter(u => !u.startsWith('GET'))).toEqual([]);
  });

  it('still offers a workspace that only another account knows as encrypted', () => {
    known('w2'); asks();
    render(<MoveDialog mode="move" user="u2" item={{ kind: 'file', file }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={() => {}} />);
    expect(screen.getByRole('option', { name: 'Team' })).toBeTruthy();
  });

  it('moves a folder with its new parent and name', async () => {
    const calls: [string, RequestInit | undefined][] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      calls.push([String(input), init]);
      return new Response(String(input).endsWith('/folders') ? JSON.stringify([{ id: 'c', name: 'C', parent: '', trashed: false }]) : '{}', { status: 200 });
    }));
    const done = vi.fn();
    render(<MoveDialog mode="move" item={{ kind: 'folder', folder: { id: 'a', name: 'A', parent: '', trashed: false } }} workspaceID="w1" workspaces={workspaces} onClose={() => {}} onDone={done} />);
    await screen.findByRole('option', { name: 'C' });
    fireEvent.change(screen.getByLabelText('Folder'), { target: { value: 'c' } });
    fireEvent.click(screen.getByRole('button', { name: 'Move' }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    const [url, init] = calls[calls.length - 1];
    expect(url).toBe('/api/drive/folders/a/location');
    expect(init?.method).toBe('PUT');
    expect(JSON.parse(String(init?.body))).toEqual({ parent: 'c', name: 'A' });
  });
});
