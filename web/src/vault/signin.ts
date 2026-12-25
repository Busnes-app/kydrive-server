import { secureFetch } from '../api';
import { lockVaultSession } from './client';
import { clearKeyring, keyringScope } from './keyring';

// signInAfresh ends this sign-in and goes to sign-in, as signing out does (App handleLogout). Ending
// it ends this browser's link to it too, so the browser is linked again to the new sign-in, whose
// KyIdentity tokens the seen-heads relay then uses.
export async function signInAfresh(go: (url: string) => void = u => location.assign(u)): Promise<void> {
  await lockVaultSession();
  if (keyringScope()) await clearKeyring();
  const r = await secureFetch('/api/auth/logout', { method: 'POST' }).catch(() => null);
  if (!r?.ok) throw new Error('Sign out failed. Try again.');
  go('/');
}
