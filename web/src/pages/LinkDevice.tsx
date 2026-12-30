import { useEffect, useRef, useState } from 'react';
import { change, record } from './drive/client';
import { Alert } from '../components/Alert';
import { useStepUp } from '../components/StepUp';
import { names } from '../brand';
import { LegalFooter } from '../components/LegalFooter';

// The desktop app opens /link?redirect=&challenge=&state=&name=&platform=. The request moves to
// session storage at once, so it survives a KyIdentity sign-in, and waits for an explicit
// Approve; the server then answers with the validated redirect carrying a one-time code.
const pending = 'ky-pending-device-link';
const platforms: Record<string, string> = { windows: 'Windows', macos: 'macOS', linux: 'Linux', 'vault-browser': 'Vault browser' };

type LinkRequest = { redirect: string; challenge: string; state: string; name: string; platform: string };

export function takeLinkRequestFromURL(): void {
  if (location.pathname.replace(/\/$/, '') !== '/link') return;
  sessionStorage.setItem(pending, location.search);
  history.replaceState(null, '', '/');
}

export function hasLinkRequest(): boolean { return sessionStorage.getItem(pending) !== null; }

// parse mirrors the server's checks, so a bad request shows an error instead of a button.
function parse(search: string): LinkRequest | null {
  const q = new URLSearchParams(search);
  const r = { redirect: q.get('redirect') ?? '', challenge: q.get('challenge') ?? '', state: q.get('state') ?? '', name: q.get('name') ?? '', platform: q.get('platform') ?? '' };
  const returnURL = URL.parse(r.redirect);
  const validReturn = r.platform === 'vault-browser'
    ? returnURL !== null && (returnURL.protocol === 'https:' || returnURL.protocol === 'http:') && r.redirect === returnURL.origin + '/'
    : /^http:\/\/(127\.0\.0\.1|\[::1\]):[1-9][0-9]{0,4}(\/[^?#]*)?$/.test(r.redirect);
  const ok = validReturn && /^[A-Za-z0-9_-]{43}$/.test(r.challenge)
    && r.state !== '' && r.state.length <= 256 && r.name.trim() === r.name && r.name !== '' && r.name.length <= 100 && Object.hasOwn(platforms, r.platform);
  return ok ? r : null;
}

export function LinkDevice({ hosted = false, onClose }: { hosted?: boolean; onClose: () => void }) {
  const [raw] = useState(() => sessionStorage.getItem(pending) ?? '');
  const [request] = useState(() => parse(raw));
  const [stepUp, stepUpNode] = useStepUp();
  const [at] = useState(() => new Date());
  const [ip, setIp] = useState('');
  const [error, setError] = useState('');
  const [sent, setSent] = useState(false);
  const once = useRef(false);

  useEffect(() => {
    void fetch('/healthz').then(r => r.json()).then((v: unknown) => { if (record(v) && typeof v.clientIp === 'string') setIp(v.clientIp); }).catch(() => {});
  }, []);

  const cancel = () => { sessionStorage.removeItem(pending); onClose(); };
  const approve = async () => {
    if (!request || once.current) return;
    once.current = true; setSent(true);
    sessionStorage.removeItem(pending);
    try {
      // A KyIdentity confirmation leaves the page: keep the request so it shows again on return.
      const v = await stepUp(() => change('/api/devices/approve', 'POST', request), () => sessionStorage.setItem(pending, raw));
      if (!record(v) || typeof v.redirect !== 'string' || !v.redirect.startsWith(request.redirect + '?')) throw new Error('Unexpected server response.');
      location.assign(v.redirect);
    } catch (e) { setError(e instanceof Error ? e.message : 'Linking failed.'); }
  };

  return <main className="auth-center" style={{ minHeight: '100vh' }}>
    <section className="panel" style={{ width: '100%', maxWidth: '32rem' }} aria-labelledby="link-device-heading">
      <h2 id="link-device-heading">{request?.platform === 'vault-browser' ? 'Link a vault browser' : 'Link a computer'}</h2>
      {!request ? <>
        <Alert>This link request is not valid. Start linking again from the {names.drive} app on your computer.</Alert>
        <div className="button-row"><button type="button" className="btn-secondary" onClick={cancel}>Close</button></div>
      </> : hosted && request.platform !== 'vault-browser' ? <>
        <Alert>The {names.drive} desktop app can't be linked with this service. Open your files in the browser.</Alert>
        <div className="button-row"><button type="button" className="btn-secondary" onClick={cancel}>Close</button></div>
      </> : <>
        <p>Link <strong>{request.name}</strong> ({platforms[request.platform]}) to your {names.drive}?</p>
        <dl className="settings-facts" style={{ margin: '1rem 0' }}>
          <dt>Request from</dt><dd className="font-mono">{ip || 'unknown'}</dd>
          <dt>Time</dt><dd>{at.toLocaleString()}</dd>
        </dl>
        {request.platform === 'vault-browser'
          ? <p className="alert alert-warn">Approve only if you started linking from {request.redirect}. This browser can access your vaults until you revoke it in Settings → Phones & apps.</p>
          : <p className="alert alert-warn">The computer can open and change every file you can, until you revoke it in Settings → Phones & apps. Approve only if you just chose Link in the {names.drive} app on this computer.</p>}
        <div className="button-row">
          <button type="button" className="btn-secondary" onClick={cancel} disabled={sent && !error}>Cancel</button>
          <button type="button" onClick={() => void approve()} disabled={sent}>Approve</button>
        </div>
        {error && <div style={{ marginTop: '1rem' }}><Alert>{error} Start linking again from the {names.drive} app.</Alert></div>}
      </>}
      {stepUpNode}
    </section>
    <LegalFooter />
  </main>;
}
