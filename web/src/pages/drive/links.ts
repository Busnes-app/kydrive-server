import { record } from './client';

// Guest links (/g/#<token>) are listed and revoked from the Share dialog. Organisation links
// (/l/#) are removed (whole-drive E2E 6).
export type GuestLink = { id: string; expires: number; created: string; created_by: string; upload_only: boolean; has_password: boolean };
export function guestLink(v: unknown): v is GuestLink {
  return record(v) && ['id', 'created', 'created_by'].every(k => typeof v[k] === 'string') && typeof v.expires === 'number' && typeof v.upload_only === 'boolean' && typeof v.has_password === 'boolean';
}
