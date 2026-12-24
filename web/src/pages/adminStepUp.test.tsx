import { afterEach, expect, it, vi } from 'vitest';
import type { ReactNode } from 'react';
import { cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { DevicePolicySettings } from './Devices';
import { DeletedWorkspaces } from './drive/DeletedWorkspaces';
import { GuestLinkSettings } from './GuestLinkSettings';
import { OfficeNetworks } from './OfficeNetworks';
import { TrashRetention } from './Settings';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

const gone = { id: 'ws1', name: 'Studio', deleted_at: '2026-10-01T10:00:00Z', deleted_by: 'Boss', used: 2048, items: 3 };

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
