function cookieValue(name: string): string {
  const prefix = `${encodeURIComponent(name)}=`;
  const item = document.cookie.split('; ').find((part) => part.startsWith(prefix));
  return item ? decodeURIComponent(item.slice(prefix.length)) : '';
}

export function secureFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  // HTTPS host-only deployments prefix the cookie with __Host-.
  const csrf = cookieValue('__Host-ky_csrf') || cookieValue('ky_csrf');
  if (csrf) headers.set('X-CSRF-Token', csrf);
  return fetch(input, { ...init, headers });
}

// e2eOnly reads the public settings: a hosted server stores only end-to-end encrypted files
// and refuses every plaintext content route. A failed read counts as not hosted; the server
// still refuses those routes itself.
export async function e2eOnly(): Promise<boolean> {
  try {
    const r = await fetch('/api/settings');
    const v: unknown = r.ok ? await r.json() : null;
    return typeof v === 'object' && v !== null && (v as { e2e_only?: unknown }).e2e_only === true;
  } catch { return false; }
}
