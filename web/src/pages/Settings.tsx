import React, { useEffect, useState } from 'react';
import { Tabs } from '@base-ui/react/tabs';
import { Database, Trash2 } from 'lucide-react';
import { Alert } from '../components/Alert';
import { useStepUp } from '../components/StepUp';
import { hasDraft, useDraft } from '../components/draft';
import { change, record, response } from './drive/client';
import { GuestLinkSettings } from './GuestLinkSettings';
import { DevicePolicySettings } from './Devices';
import { OfficeNetworks } from './OfficeNetworks';
import { KyPostStatus } from './KyPost';
import { names } from '../brand';

const trashURL = '/api/drive/trash-retention';

function trashDays(v: unknown): number {
  if (!record(v) || typeof v.trash_days !== 'number') throw new Error('Invalid server response');
  return v.trash_days;
}
const isNumber = (v: unknown): v is number => typeof v === 'number';

// TrashRetention is the drive-wide trash purge age; a workspace's own trash setting overrides it.
export const TrashRetention: React.FC = () => {
  const [days, setDays] = useState<number | null>(null);
  const [stepUp, stepUpNode] = useStepUp();
  const draft = useDraft('trash', isNumber);
  const [saved, setSaved] = useState<number | null>(null);
  const [loadError, setLoadError] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let live = true;
    void (async () => {
      try {
        const d = trashDays(await response(await fetch(trashURL)));
        if (live) { setDays(draft.take() ?? d); setSaved(d); }
      } catch (e) {
        if (live) setLoadError(e instanceof Error ? e.message : 'Could not load the trash setting');
      }
    })();
    return () => { live = false; };
  }, []);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError('');
    try {
      const d = trashDays(await stepUp(() => change(trashURL, 'PUT', { trash_days: days }), () => { if (days !== null) draft.keep(days); }));
      setDays(d);
      setSaved(d);
      draft.done();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not save the trash setting');
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="panel" aria-labelledby="trash-settings-heading">
      <div className="panel-header"><div><Trash2 size={20} aria-hidden="true" /><h2 id="trash-settings-heading" className="panel-title" style={{ margin: 0 }}>Trash</h2></div></div>
      <p className="panel-desc">
        Applies to every workspace, including each person&apos;s My files, unless the workspace sets its own trash retention. Items are permanently deleted from the drive; only backups can bring them back. Deleted workspaces are kept this long too, then purged with everything in them, so a lower value can purge one at once. 0 keeps trash until someone empties it, and deleted workspaces until they are restored.
      </p>
      {loadError ? <Alert>{loadError}</Alert> : days === null ? <p className="hint">Loading…</p> : (
        <form onSubmit={save} className="form-row">
          <label className="field">
            Delete trashed items after (days)
            <input type="number" min={0} max={3650} required value={Number.isNaN(days) ? '' : days} onChange={(e) => setDays(e.target.valueAsNumber)} />
          </label>
          <button type="submit" className="btn-secondary" disabled={busy}>Save</button>
        </form>
      )}
      {saved !== null && (
        <p role="status" className="hint" style={{ marginTop: '.75rem' }}>
          {saved === 0 ? 'Trash is kept until someone empties it.' : `Trashed items are permanently deleted after ${saved} days.`}
        </p>
      )}
      {draft.note}
      {error && <div style={{ marginTop: '.75rem' }}><Alert>{error}</Alert></div>}
      {stepUpNode}
    </section>
  );
};

interface SettingsProps {
  settings: Record<string, unknown> | null;
  onOpenAppearance: () => void;
}

const sections = [['trash', 'Trash'], ['guest', 'Guest links'], ['computers', 'Computers'], ['networks', 'Office networks'], ['system', 'System']] as const;
type Section = typeof sections[number][0];

export const Settings: React.FC<SettingsProps> = ({ settings, onOpenAppearance }) => {
  const driver = typeof settings?.db_driver === 'string' ? settings.db_driver : 'sqlite';
  // Someone back from a confirmation finds the section they left; its form is named like it (useDraft).
  const [tab, setTab] = useState<Section>(() => sections.find(([id]) => hasDraft(id))?.[0] ?? 'trash');
  // Hosted refuses guest links (they serve plaintext), so their policy is not offered there.
  const hosted = settings?.e2e_only === true;
  const shown = hosted ? sections.filter(([id]) => id !== 'guest') : sections;
  return (
    <section className="page">
      <header className="ky-page-head">
        <div>
          <h1 className="ky-page-title">Server settings</h1>
          <p className="ky-page-lede">Drive-wide rules for trash, guest links, linked computers and office networks.</p>
        </div>
      </header>
      <Tabs.Root value={tab} onValueChange={v => setTab(v as Section)}>
        <Tabs.List className="tabs" aria-label="Settings sections">
          {shown.map(([id, label]) => <Tabs.Tab key={id} value={id} className="tab">{label}</Tabs.Tab>)}
        </Tabs.List>
        <Tabs.Panel value="trash" className="settings-panel"><TrashRetention /></Tabs.Panel>
        {!hosted && <Tabs.Panel value="guest" className="settings-panel"><GuestLinkSettings /></Tabs.Panel>}
        <Tabs.Panel value="computers" className="settings-panel"><DevicePolicySettings /></Tabs.Panel>
        <Tabs.Panel value="networks" className="settings-panel"><OfficeNetworks /></Tabs.Panel>
        <Tabs.Panel value="system" className="settings-panel"><section className="panel" aria-labelledby="system-heading">
          <div className="panel-header"><div><Database size={20} aria-hidden="true" /><h2 id="system-heading" className="panel-title" style={{ margin: 0 }}>System</h2></div></div>
          <dl className="settings-facts">
            <dt>Database</dt><dd><span className="badge font-mono">{driver}</span> One SQLite database, one writer</dd>
            <dt>{names.mail}</dt><KyPostStatus />
            <dt>Theme on this browser</dt><dd><button type="button" className="btn-secondary" onClick={onOpenAppearance}>Open Appearance</button></dd>
          </dl>
          <p className="hint" style={{ marginTop: '.75rem' }}>The theme follows this device until someone picks one; each browser keeps its own choice.</p>
        </section></Tabs.Panel>
      </Tabs.Root>
    </section>
  );
};
