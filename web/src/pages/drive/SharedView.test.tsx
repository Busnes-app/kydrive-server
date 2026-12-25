import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { SharedView } from './SharedView';

afterEach(() => { cleanup(); localStorage.clear(); vi.unstubAllGlobals(); });

const json = (v: unknown) => new Response(JSON.stringify(v), { status: 200, headers: { 'Content-Type': 'application/json' } });

describe('SharedView', () => {
  it('lists shared items and browses into a shared folder', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url === '/api/drive/shared-with-me') return json([
        { kind: 'folder', id: 'd1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Budgets', role: 'editor' },
        { kind: 'file', id: 'f9', workspace: 'w2', workspace_name: 'Ann Lee', parent: '', name: 'draft.docx', role: 'reader' },
      ]);
      if (url === '/api/drive/folders/d1/children') return json({ folder: { id: 'd1', name: 'Budgets', parent: '', trashed: false }, folders: [{ id: 'd2', name: '2026', parent: 'd1', trashed: false }], files: [{ id: 'f1', name: 'q1.xlsx', parent: 'd1', revision: 2, size: 2048, trashed: false }] });
      return json({ folder: {}, folders: [], files: [] });
    }));
    render(<SharedView openInNewTab={false} />);
    expect((await screen.findAllByText('Finance · Editor')).length).toBeGreaterThan(0);
    expect(screen.getAllByText('Ann Lee · Reader').length).toBeGreaterThan(0);
    expect(screen.getByRole('link', { name: 'draft.docx' }).getAttribute('href')).toBe('/api/drive/files/f9/download');
    fireEvent.click(screen.getByRole('button', { name: 'Budgets' }));
    expect(await screen.findByRole('link', { name: 'q1.xlsx' })).toBeTruthy();
    expect(screen.getAllByText('2.0 KiB').length).toBeGreaterThan(0);
    expect(screen.getByRole('button', { name: '2026' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Actions for q1.xlsx' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Shared with me' }));
    expect((await screen.findAllByText('Finance · Editor')).length).toBeGreaterThan(0);
  });

  describe('with an item of a workspace this browser knows as encrypted', () => {
    const TITLE = 'This isn\'t the encrypted folder this browser knows';
    const know = (workspace: string, user = 'u1') => localStorage.setItem(`kydrive-vault-workspace:${user}:${workspace}`, 'v');
    function shared() {
      const urls: string[] = [];
      vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        urls.push(`${init?.method ?? 'GET'} ${url}`);
        if (url === '/api/drive/shared-with-me') return json([
          { kind: 'folder', id: 'd1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Budgets', role: 'manager' },
          { kind: 'file', id: 'f8', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'q1.xlsx', role: 'editor' },
          { kind: 'file', id: 'f9', workspace: 'w2', workspace_name: 'Ann Lee', parent: '', name: 'draft.txt', role: 'reader' },
        ]);
        return json({ folders: [{ id: 'd2', name: '2026', parent: 'd1', trashed: false }], files: [{ id: 'f1', name: 'q2.xlsx', parent: 'd1', revision: 2, size: 1, trashed: false }] });
      }));
      return urls;
    }

    it.each([false, true])('opens nothing and offers nothing (hosted: %s)', async (hosted) => {
      know('w1');
      const urls = shared();
      render(<SharedView user="u1" hosted={hosted} openInNewTab={false} />);
      expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
      expect(screen.getByText(/in the workspace Finance before\. The server now shows the workspace Finance as not encrypted/)).toBeTruthy();
      expect(screen.getByText(/Don't add files here\.$/)).toBeTruthy();
      expect(screen.getByText('Budgets')).toBeTruthy();
      expect(screen.getByText('q1.xlsx')).toBeTruthy();
      expect(screen.getAllByRole('button').map(b => b.textContent || b.getAttribute('aria-label'))).toEqual(['Check again', 'Shared with me', 'Actions for draft.txt']);
      expect([...document.querySelectorAll('[href]')].map(a => a.textContent)).toEqual(hosted ? [] : ['draft.txt']);
      expect(urls).toEqual(['GET /api/drive/shared-with-me']);
      localStorage.clear();
      fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
      expect(await screen.findByRole('button', { name: 'Budgets' })).toBeTruthy();
      expect(urls).toEqual(['GET /api/drive/shared-with-me', 'GET /api/drive/shared-with-me']);
    });

    it('closes an open folder and sends nothing once another tab came to know it', async () => {
      const urls = shared();
      render(<SharedView user="u1" openInNewTab={false} />);
      fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
      await screen.findByText('q2.xlsx');
      fireEvent.click(screen.getByRole('button', { name: 'New' }));
      fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' }));
      fireEvent.change(screen.getByLabelText('Folder name'), { target: { value: 'Drafts' } });
      const form = screen.getByRole('dialog').querySelector('form')!, before = urls.length;
      know('w1');
      fireEvent.submit(form);
      expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
      expect(screen.queryByText('q2.xlsx')).toBeNull();
      expect(screen.queryByRole('dialog')).toBeNull();
      expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
      expect(urls.slice(before)).toEqual([]);
    });

    it('uploads nothing into a folder another tab came to know', async () => {
      const urls = shared();
      render(<SharedView user="u1" openInNewTab={false} />);
      fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
      await screen.findByText('q2.xlsx');
      const before = urls.length;
      know('w1');
      fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['x'], 'x.txt')] } });
      expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
      expect(urls.slice(before)).toEqual([]);
    });

    it('moves nothing to the trash there', async () => {
      const urls = shared();
      render(<SharedView user="u1" openInNewTab={false} />);
      fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Actions for q2.xlsx' }));
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Move to trash' }));
      const go = await screen.findByRole('button', { name: 'Move to trash' }), before = urls.length;
      know('w1');
      fireEvent.click(go);
      expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
      expect(urls.slice(before)).toEqual([]);
    });

    it('opens no tab for a new document there', async () => {
      const urls = shared(), open = vi.spyOn(window, 'open');
      render(<SharedView user="u1" openInNewTab />);
      fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
      await screen.findByText('q2.xlsx');
      fireEvent.click(screen.getByRole('button', { name: 'New' }));
      fireEvent.click(await screen.findByRole('menuitem', { name: 'New whiteboard' }));
      const form = (await screen.findByRole('dialog')).querySelector('form')!, before = urls.length;
      know('w1');
      fireEvent.submit(form);
      expect(await screen.findByRole('heading', { name: TITLE })).toBeTruthy();
      expect([open.mock.calls, urls.slice(before)]).toEqual([[], []]);
      open.mockRestore();
    });

    it('renames nothing there', async () => {
      const urls = shared();
      render(<SharedView user="u1" openInNewTab={false} />);
      fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
      fireEvent.click(await screen.findByRole('button', { name: 'Actions for q2.xlsx' }));
      fireEvent.click(await screen.findByRole('menuitem', { name: 'Rename' }));
      const form = (await screen.findByRole('dialog')).querySelector('form')!, before = urls.length;
      know('w1');
      fireEvent.submit(form);
      expect(await screen.findByText(/knows this workspace as encrypted/)).toBeTruthy();
      expect(urls.slice(before)).toEqual([]);
    });

    it('stays as it was for another account', async () => {
      know('w1', 'u1'); shared();
      render(<SharedView user="u2" openInNewTab={false} />);
      expect(await screen.findByRole('button', { name: 'Budgets' })).toBeTruthy();
      expect(screen.queryByRole('heading', { name: TITLE })).toBeNull();
    });
  });

  it('says when nothing is shared', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => json([])));
    render(<SharedView openInNewTab={false} />);
    expect(await screen.findByText('Nothing shared with you yet')).toBeTruthy();
  });

  it('lets an editor add and manage files inside a shared folder, never at the top', async () => {
    const calls: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input), method = init?.method ?? 'GET';
      if (method !== 'GET') calls.push(`${method} ${url} ${String(init?.body ?? '')}`);
      if (url === '/api/drive/shared-with-me') return json([
        { kind: 'folder', id: 'd1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Budgets', role: 'editor' },
        { kind: 'folder', id: 'r1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Read only', role: 'reader' },
      ]);
      if (url === '/api/drive/folders/d1/children') return json({ folders: [{ id: 'd2', name: '2026', parent: 'd1', trashed: false }], files: [{ id: 'f1', name: 'q1.xlsx', parent: 'd1', revision: 2, size: 2048, trashed: false }] });
      if (url.endsWith('/folders') && method === 'POST') return json({ id: 'd3', name: 'Drafts', parent: 'd1', trashed: false });
      return json({ folders: [], files: [] });
    }));
    render(<SharedView openInNewTab={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Actions for folder Budgets' }));
    expect(screen.queryByRole('menuitem', { name: 'Rename' })).toBeNull();
    expect(screen.queryByRole('menuitem', { name: 'Move to trash' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Budgets' }));
    expect(await screen.findByRole('link', { name: 'q1.xlsx' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Upload files' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'New' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'New folder' }));
    const dialog = await screen.findByRole('dialog');
    fireEvent.change(within(dialog).getByLabelText('Folder name'), { target: { value: 'Drafts' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create' }));
    await waitFor(() => expect(calls).toContain('POST /api/drive/workspaces/w1/folders {"parent":"d1","name":"Drafts"}'));
    fireEvent.click(screen.getByRole('button', { name: 'Actions for q1.xlsx' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Move to trash' }));
    // The holder cannot open the owner's trash: confirm first, naming who can restore it.
    const ask = await screen.findByRole('dialog');
    expect(ask.textContent).toContain('Ask whoever shared it with you to restore it');
    expect(calls.some(c => c.includes('/trash'))).toBe(false);
    fireEvent.click(within(ask).getByRole('button', { name: 'Move to trash' }));
    await waitFor(() => expect(calls).toContain('PUT /api/drive/files/f1/trash {"revision":2,"trashed":true}'));
    fireEvent.click(screen.getByRole('button', { name: 'Actions for folder 2026' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Rename' }));
    const rename = await screen.findByRole('dialog');
    fireEvent.change(within(rename).getByLabelText('Name'), { target: { value: '2027' } });
    fireEvent.click(within(rename).getByRole('button', { name: 'Rename' }));
    await waitFor(() => expect(calls).toContain('PUT /api/drive/folders/d2/location {"parent":"d1","name":"2027"}'));
  });

  it('offers a reader no changes inside a shared folder', async () => {
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => String(input) === '/api/drive/shared-with-me'
      ? json([{ kind: 'folder', id: 'r1', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'Read only', role: 'reader' }])
      : json({ folders: [], files: [{ id: 'f1', name: 'q1.xlsx', parent: 'r1', revision: 2, size: 2048, trashed: false }] })));
    render(<SharedView openInNewTab={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Read only' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Actions for q1.xlsx' }));
    expect(screen.queryByRole('menuitem', { name: 'Move to trash' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'New' })).toBeNull();
  });

  it('never shows or acts on the previous folder while another loads or fails', async () => {
    const calls: string[] = [];
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input), method = init?.method ?? 'GET';
      if (method !== 'GET') calls.push(`${method} ${url}`);
      if (url === '/api/drive/shared-with-me') return json([
        { kind: 'folder', id: 'a', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'A', role: 'editor' },
        { kind: 'folder', id: 'b', workspace: 'w1', workspace_name: 'Finance', parent: '', name: 'B', role: 'editor' },
      ]);
      if (url === '/api/drive/folders/a/children') return json({ folders: [], files: [{ id: 'fa', name: 'a.txt', parent: 'a', revision: 1, size: 1, trashed: false }] });
      return new Response(JSON.stringify({ error: 'Folder unavailable' }), { status: 500, headers: { 'Content-Type': 'application/json' } });
    }));
    render(<SharedView openInNewTab={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'A' }));
    expect(await screen.findByRole('link', { name: 'a.txt' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Shared with me' }));
    fireEvent.click(await screen.findByRole('button', { name: 'B' }));
    expect(await screen.findByText('Folder unavailable')).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    expect(calls).toEqual([]);
  });
});
