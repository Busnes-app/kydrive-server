// The mark a deliberate sign-out leaves for the other tabs of this browser. A tab that finds its sign-in
// over signs in again by itself, which must not undo a sign-out: on a shared computer nobody may be there
// any more. It is written before the server ends the sign-in, so no tab sees the end without the mark, and
// again after it, so a tab that is open hears of it once the sign-in is over.
const MARK = 'kydrive-signed-out';

export function signedOut(): string | null {
  try { return localStorage.getItem(MARK); } catch { return null; }
}
export function markSignedOut(): void {
  try { localStorage.setItem(MARK, crypto.randomUUID()); } catch { /* no storage, nothing to tell */ }
}
// forgetSignedOut is for a new sign-in: it drops the mark read before the server was asked, not a later one.
export function forgetSignedOut(mark: string | null): void {
  try { if (mark && signedOut() === mark) localStorage.removeItem(MARK); } catch { /* see above */ }
}
// onSignedOut calls back when another tab signs out.
export function onSignedOut(heard: () => void): () => void {
  const listen = (e: StorageEvent) => { if (e.key === MARK && e.newValue) heard(); };
  window.addEventListener('storage', listen);
  return () => window.removeEventListener('storage', listen);
}
