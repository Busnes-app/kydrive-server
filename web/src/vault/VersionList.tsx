import { Alert } from '../components/Alert';
import { Dialog } from '../components/Dialog';
import { bytes } from '../pages/drive/client';
import type { Item, Version } from './client';

// VersionList lists an encrypted file's versions, newest first. They carry no date, only their order.
export function VersionList({ item, name, versions, busy, canDelete, note, error, onDownload, onDelete, onClose }: {
  item: Item; name: string; versions: Version[]; busy: boolean; canDelete: boolean; note: string; error: string;
  onDownload: (v: Version) => void; onDelete: (v: Version) => void; onClose: () => void;
}) {
  return <Dialog title="Version history" description={name} onClose={onClose}
    footer={<button type="button" className="btn-secondary" onClick={onClose}>Close</button>}>
    {error && <Alert>{error}</Alert>}
    <p>Older versions count as used storage.{note && ` ${note}`}</p>
    <table className="drive-versions">
      <thead><tr><th>Version</th><th>Size</th><th><span className="sr-only">Actions</span></th></tr></thead>
      <tbody>{versions.map(v => <tr key={v.number}>
        <td>Version {v.number}{v.number === item.latest && <> <span className="badge">Current</span></>}</td>
        <td>{bytes(v.size)}</td>
        <td><div className="button-row end" style={{ marginTop: 0 }}>
          <button className="btn-secondary btn-sm" disabled={busy} aria-label={`Download version ${v.number}`} onClick={() => onDownload(v)}>Download</button>
          {canDelete && v.number !== item.latest && <button className="btn-danger-quiet btn-sm" disabled={busy} aria-label={`Delete version ${v.number}`} onClick={() => onDelete(v)}>Delete</button>}
        </div></td>
      </tr>)}</tbody>
    </table>
  </Dialog>;
}
