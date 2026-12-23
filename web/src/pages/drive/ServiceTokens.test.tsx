import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { ServiceTokens } from './ServiceTokens';
import type { Workspace } from './client';

const ws: Workspace = { kind: 'shared', id: 'ws-1', name: 'Engineering', quota: 1024, used: 0, role: 'manager', trash_days: 0, keep_versions: 0, editors_share: false, items: 1 };

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

describe('ServiceTokens', () => {
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('shows active and expired tokens with expiry dates and renews an expired token', async () => {
    const now = Math.floor(Date.now() / 1000);
    const activeExp = now + 60 * 86400;
    const expiredExp = now - 3600;
    const renewedExp = now + 90 * 86400;
    let list = [
      { id: 't-active', workspace: ws.id, name: 'Nightly sync', role: 'reader', expires: activeExp, expired: false },
      { id: 't-expired', workspace: ws.id, name: 'Old importer', role: 'editor', expires: expiredExp, expired: true },
    ];
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? 'GET';
      if (method === 'GET' && url === `/api/drive/workspaces/${ws.id}/tokens`) return jsonResponse(list);
      if (method === 'POST' && url === '/api/drive/tokens/t-expired/renew') {
        list = [
          list[0],
          { id: 't-renewed', workspace: ws.id, name: 'Old importer', role: 'editor', expires: renewedExp, expired: false },
        ];
        return jsonResponse({ id: 't-renewed', token: 'fresh-secret-token', name: 'Old importer', role: 'editor', expires: renewedExp }, 201);
      }
      return jsonResponse({ error: 'unexpected' }, 404);
    });

    render(<ServiceTokens workspace={ws} />);

    const ul = await screen.findByRole('list', { name: 'Service tokens' });
    expect(within(ul).getByText('Nightly sync')).toBeTruthy();
    expect(within(ul).getByText('Old importer')).toBeTruthy();
    expect(within(ul).getByText('Expired', { selector: '.ky-status' })).toBeTruthy();

    const renewButtons = within(ul).getAllByRole('button', { name: 'Renew' });
    fireEvent.click(renewButtons[1]);

    const confirmBtn = await screen.findByRole('button', { name: 'Renew token' });
    fireEvent.click(confirmBtn);

    const tokenInput = await screen.findByLabelText('New service token') as HTMLInputElement;
    expect(tokenInput.value).toBe('fresh-secret-token');
    await waitFor(() => expect(within(ul).queryByText('Expired', { selector: '.ky-status' })).toBeNull());
    expect(fetchMock).toHaveBeenCalledWith('/api/drive/tokens/t-expired/renew', expect.objectContaining({ method: 'POST' }));
  });

  it('says what ends a token', async () => {
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => jsonResponse([]));
    render(<ServiceTokens workspace={ws} />);
    await screen.findByText('No service tokens yet.');
    for (const reason of [/expires after 90 days/, /manager revokes it/, /signs out everywhere/, /changes or resets their password/, /lacks access to this workspace/, /ordinary sign-out does not end it/]) {
      expect(screen.getByText(reason)).toBeTruthy();
    }
  });

  it('creates a new token and shows its one-time secret', async () => {
    const now = Math.floor(Date.now() / 1000);
    const createdExp = now + 90 * 86400;
    let list: unknown[] = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? 'GET';
      if (method === 'GET' && url === `/api/drive/workspaces/${ws.id}/tokens`) return jsonResponse(list);
      if (method === 'POST' && url === `/api/drive/workspaces/${ws.id}/tokens`) {
        list = [{ id: 't-new', workspace: ws.id, name: 'CI bot', role: 'editor', expires: createdExp, expired: false }];
        return jsonResponse({ id: 't-new', token: 'created-secret-value', expires: createdExp }, 201);
      }
      return jsonResponse({ error: 'unexpected' }, 404);
    });

    render(<ServiceTokens workspace={ws} />);
    expect(await screen.findByText('No service tokens yet.')).toBeTruthy();

    fireEvent.change(screen.getByLabelText('Token name'), { target: { value: 'CI bot' } });
    fireEvent.change(screen.getByLabelText('Access'), { target: { value: 'editor' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create token' }));

    const tokenInput = await screen.findByLabelText('New service token') as HTMLInputElement;
    expect(tokenInput.value).toBe('created-secret-value');
    const ul = await screen.findByRole('list', { name: 'Service tokens' });
    expect(within(ul).getByText('CI bot')).toBeTruthy();
  });

  it('clears stale tokens on workspace switch and ignores late responses from the previous workspace', async () => {
    const ws2: Workspace = { ...ws, id: 'ws-2', name: 'Operations' };
    const exp = Math.floor(Date.now() / 1000) + 60 * 86400;
    let resolveWs1!: (r: Response) => void;
    const ws1Promise = new Promise<Response>(resolve => { resolveWs1 = resolve; });
    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === `/api/drive/workspaces/${ws.id}/tokens`) return ws1Promise;
      if (url === `/api/drive/workspaces/${ws2.id}/tokens`) {
        return jsonResponse([{ id: 't-ws2', workspace: ws2.id, name: 'Ops bot', role: 'reader', expires: exp, expired: false }]);
      }
      return jsonResponse({ error: 'unexpected' }, 404);
    });

    const { rerender } = render(<ServiceTokens workspace={ws} />);
    rerender(<ServiceTokens workspace={ws2} />);

    const ul = await screen.findByRole('list', { name: 'Service tokens' });
    expect(within(ul).getByText('Ops bot')).toBeTruthy();

    resolveWs1(jsonResponse([{ id: 't-ws1', workspace: ws.id, name: 'Stale Eng bot', role: 'editor', expires: exp, expired: false }]));
    await new Promise(r => setTimeout(r, 20));
    expect(within(ul).getByText('Ops bot')).toBeTruthy();
    expect(within(ul).queryByText('Stale Eng bot')).toBeNull();
  });
});
