import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, screen, waitFor } from '@testing-library/react';

// draw is what Excalidraw calls after each change, the restored scene first.
let draw: (...scene: unknown[]) => void = () => {};
let scene = 'first';
const loaded = vi.fn(async () => ({ elements: [], appState: {}, files: {} }));
vi.mock('@excalidraw/excalidraw/index.css', () => ({}));
vi.mock('@excalidraw/excalidraw', () => {
  const Item = () => null;
  const MainMenu = Object.assign(() => null, { Item, Separator: Item, DefaultItems: new Proxy({}, { get: () => Item }) });
  return {
    Excalidraw: ({ onChange, renderTopRightUI }: { onChange: typeof draw; renderTopRightUI: (mobile: boolean) => React.ReactNode }) => { draw = onChange; return <div>board{renderTopRightUI(false)}</div>; },
    MainMenu, loadFromBlob: loaded, serializeAsJSON: () => scene,
  };
});

const know = (user = 'u1') => localStorage.setItem(`kydrive-vault-workspace:${user}:w1`, 'v');
let calls: string[];
beforeEach(() => {
  vi.resetModules(); loaded.mockClear();
  calls = []; scene = 'first';
  localStorage.clear();
  document.body.innerHTML = '<div id="root"></div>';
  window.history.replaceState(null, '', '/whiteboard.html?file=f1');
  vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => {
    const url = String(i);
    calls.push(`${o?.method ?? 'GET'} ${url.split('?')[0]}`);
    if (url === '/api/settings') return Response.json({});
    if (url === '/api/auth/me') return Response.json({ authenticated: true, user: { id: 'u1' } });
    if (url === '/api/drive/files/f1') return Response.json({ id: 'f1', workspace: 'w1', parent: '', name: 'Plan.excalidraw', revision: 1, editable: true });
    return url.endsWith('/download') ? new Response('{}') : Response.json({ revision: 2 });
  });
});
afterEach(() => { vi.unstubAllGlobals(); document.body.innerHTML = ''; });
const saves = () => calls.filter(c => c.startsWith('POST')).length;

describe('a whiteboard in a workspace this browser knows as encrypted', () => {
  it('is not opened', async () => {
    know();
    await act(async () => { await import('./main'); });
    expect((await screen.findByRole('alert')).textContent).toContain('knows this workspace as encrypted');
    expect(calls).not.toContain('GET /api/drive/files/f1/download');
    expect(loaded).not.toHaveBeenCalled();
  });

  it('is saved no more once another tab knows it, and says so', async () => {
    know('u2'); // another account's
    await act(async () => { await import('./main'); });
    await screen.findByText('board');
    act(() => draw([], {}, {}));
    scene = 'second';
    act(() => draw([], {}, {}));
    await waitFor(() => expect(saves()).toBe(1), { timeout: 5000 });
    know();
    scene = 'third';
    act(() => draw([], {}, {}));
    await waitFor(() => expect(screen.getAllByText(/^Not saved: this browser knows this workspace as encrypted$/).length).toBeGreaterThan(0), { timeout: 5000 });
    act(() => draw([], {}, {}));
    await new Promise(r => setTimeout(r, 1200));
    expect(saves()).toBe(1);
  });
});
