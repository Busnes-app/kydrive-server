// The vault this browser knows in a workspace, apart from the vault client: pages that write readable
// files ask it too, and one of them (the whiteboard) is a bundle of its own.

// placeName holds the vault this browser knows in a workspace, from its first shown check on. The
// binding is only the server's word, so another vault, or none, is refused there (expectVault).
export const placeName = (user: string, workspace: string) => `kydrive-vault-workspace:${user}:${workspace}`;
// knownVault is that vault, null when this browser knows none there.
export function knownVault(user: string, workspace: string): string | null {
  // Without storage no workspace opens encrypted here at all, so none is known.
  try { return localStorage.getItem(placeName(user, workspace)); } catch { return null; }
}

export class KnownEncrypted extends Error {
  constructor() { super('This browser knows this workspace as encrypted, so nothing readable is opened, added or changed there.'); }
}
// refuseReadable stops readable work in a workspace that this browser knows as encrypted, whatever the
// server says it is now. Another tab may have learned it since, so it is asked before each write.
export function refuseReadable(user: string, workspace: string) { if (knownVault(user, workspace) !== null) throw new KnownEncrypted(); }
