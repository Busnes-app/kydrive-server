import { secureFetch } from '../api';
import { lockVaultSession } from './client';
import { clearKeyring, endKeyring, keyringScope } from './keyring';

// signInAfresh ends this sign-in and goes to sign-in, as signing out does (App handleLogout). Ending
// it ends this browser's link to it too, so the browser is linked again to the new sign-in, whose
// KyIdentity tokens the seen-heads relay then uses.
export async function signInAfresh(go: (url: string) => void = u => location.assign(u)): Promise<void> {
  await lockVaultSession();
  if (keyringScope()) {
    // A sign-in that already ran out is no sign-out: the server says so, as at a page load.
    const me: unknown = await fetch('/api/auth/me').then(r => r.ok ? r.json() as Promise<unknown> : null).catch(() => null);
    const over = typeof me === 'object' && me !== null && (me as { authenticated?: unknown }).authenticated === false ? me as { ended?: unknown; key_until?: unknown } : null;
    if (over) {
      // Nothing is left to sign out of, and a sign-out would make the server forget why it ended.
      await endKeyring(over.ended, over.key_until);
      return go('/');
    }
    await clearKeyring();
  }
  const r = await secureFetch('/api/auth/logout', { method: 'POST' }).catch(() => null);
  if (!r?.ok) throw new Error('Sign out failed. Try again.');
  go('/');
}
