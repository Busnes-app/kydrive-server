import { useState } from 'react';
import type { ReactNode } from 'react';
import { Alert } from './Alert';
import { names } from '../brand';

const prefix = 'kydrive.draft.';
// A confirmation takes a minute or two. What is older was given up.
const maxAge = 15 * 60_000;

function stored(key: string): unknown {
  try {
    const d = JSON.parse(sessionStorage.getItem(prefix + key) ?? 'null') as { at: number; value: unknown } | null;
    const age = d ? Date.now() - d.at : NaN;
    return age >= 0 && age < maxAge ? d?.value : undefined;
  } catch { return undefined; }
}

// hasDraft reports whether the form named key left something behind.
export function hasDraft(key: string): boolean { return stored(key) !== undefined; }

// useDraft keeps what someone entered in the form named key while a confirmation takes them to
// KyIdentity and back (useStepUp's beforeLeave). take hands it back once; note then says that it is
// not saved yet, until done is called after a save. Nothing is sent by itself.
export function useDraft<T>(key: string, valid: (v: unknown) => v is T): { keep: (v: T) => void; take: () => T | null; done: () => void; note: ReactNode } {
  const [back, setBack] = useState(false);
  const drop = () => sessionStorage.removeItem(prefix + key);
  return {
    keep: v => sessionStorage.setItem(prefix + key, JSON.stringify({ at: Date.now(), value: v })),
    take: () => {
      const v = stored(key);
      drop();
      if (!valid(v)) return null;
      setBack(true);
      return v;
    },
    done: () => { drop(); setBack(false); },
    note: back && <Alert tone="info">This is what you entered before you went to {names.account}. It isn&apos;t saved yet.</Alert>,
  };
}
