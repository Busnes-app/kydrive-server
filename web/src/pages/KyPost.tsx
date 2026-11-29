import React, { useEffect, useState } from 'react';
import { Alert } from '../components/Alert';
import { change, record, response } from './drive/client';
import { names } from '../brand';

type Switch = { paired: boolean; enabled: boolean };
const isSwitch = (v: unknown): v is Switch => record(v) && typeof v.paired === 'boolean' && typeof v.enabled === 'boolean';

/** KyPostSwitch is the user's "Let KyPost save my mail attachments", shown only while paired.
 * KyPost's links and guest links are removed (whole-drive E2E 6, OQ4 a). */
export const KyPostSwitch: React.FC = () => {
  const [state, setState] = useState<Switch | null>(null);
  const [error, setError] = useState('');
  useEffect(() => {
    let live = true;
    void fetch('/api/drive/kypost').then(response).then(v => { if (live && isSwitch(v)) setState(v); }).catch(() => undefined);
    return () => { live = false; };
  }, []);
  if (!state?.paired) return null;
  const set = async (body: { enabled: boolean }) => {
    setError('');
    try {
      const v = await change('/api/drive/kypost', 'PUT', body);
      if (isSwitch(v)) setState(v);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not save the setting');
    }
  };
  return <>
    <label className="app-preference"><input type="checkbox" checked={state.enabled} onChange={e => void set({ enabled: e.target.checked })} />Let {names.mail} save my mail attachments</label>
    <p className="hint">{names.mail} can save mail attachments to a Mail attachments folder in My files. It cannot open, list, share or delete anything.</p>
    {error && <Alert>{error}</Alert>}
  </>;
};

type Link = { connected: boolean; source?: string; url?: string; reason?: string };
const reasons: Record<string, string> = {
  pending: 'Not checked yet',
  no_kyidentity: `${names.account} sign-in is not set up`,
  no_peer: `${names.account} has not paired ${names.mail} with ${names.drive}`,
  unauthorized: `${names.account} refused ${names.drive}’s sign-in credentials`,
  unreachable: `${names.account} did not answer`,
  invalid_peer: `${names.account} gave a ${names.mail} address that is not https://host`,
};

/** KyPostStatus is the administrator's view of the KyPost pairing. It never shows the secret. */
export const KyPostStatus: React.FC = () => {
  const [link, setLink] = useState<Link | null>(null);
  useEffect(() => {
    let live = true;
    void fetch('/api/settings/kypost').then(response).then(v => { if (live && record(v) && typeof v.connected === 'boolean') setLink(v as Link); }).catch(() => undefined);
    return () => { live = false; };
  }, []);
  if (!link) return <dd>Unknown</dd>;
  if (!link.connected) return <dd>Not connected: {reasons[link.reason ?? ''] ?? link.reason}</dd>;
  return <dd>Connected {link.source === 'environment' ? 'by the environment' : `through ${names.account}`} <span className="font-mono">{link.url}</span></dd>;
};
