import { afterEach, describe, expect, it, vi } from 'vitest';
import { names } from '../brand';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { KyPostStatus, KyPostSwitch } from './KyPost';

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

describe('KyPostSwitch', () => {
  it('is hidden while KyPost is not paired', async () => {
    const fetcher = vi.fn(async () => Response.json({ paired: false, enabled: false }));
    vi.stubGlobal('fetch', fetcher);
    const { container } = render(<KyPostSwitch />);
    await vi.waitFor(() => expect(fetcher).toHaveBeenCalled());
    expect(container.textContent).toBe('');
  });

  it('shows the stored choice and saves a change', async () => {
    let enabled = true;
    const calls: RequestInit[] = [];
    vi.stubGlobal('fetch', vi.fn(async (_: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'PUT') { calls.push(init); enabled = JSON.parse(String(init.body)).enabled; }
      return Response.json({ paired: true, enabled });
    }));
    render(<KyPostSwitch />);
    const box = await screen.findByLabelText<HTMLInputElement>(`Let ${names.mail} save my mail attachments`);
    expect(box.checked).toBe(true);
    fireEvent.click(box);
    await vi.waitFor(() => expect(box.checked).toBe(false));
    expect(JSON.parse(String(calls[0].body))).toEqual({ enabled: false });
  });

  it('offers no guest-link switch, even from a server that still reports one', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ paired: true, enabled: true, guest_policy: true, guest_links: false })));
    render(<KyPostSwitch />);
    await screen.findByLabelText(`Let ${names.mail} save my mail attachments`);
    expect(screen.queryByLabelText(/guest links/)).toBeNull();
  });
});

describe('KyPostStatus', () => {
  it('names the source and address, or why it is not connected', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ connected: true, source: 'kyidentity', url: 'https://post.example' })));
    render(<dl><KyPostStatus /></dl>);
    expect(await screen.findByText(new RegExp(`Connected through ${names.account}`))).toBeTruthy();
    cleanup();
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ connected: false, reason: 'no_peer' })));
    render(<dl><KyPostStatus /></dl>);
    expect(await screen.findByText(`Not connected: ${names.account} has not paired ${names.mail} with ${names.drive}`)).toBeTruthy();
  });
});
