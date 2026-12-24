import { LoginLoader } from '../LoginLoader';
import { useEffect, useRef, type ReactNode } from 'react';
import { names, profile } from '../brand';
import { startSignIn } from '../vault/keyring';
import { LegalFooter } from '../components/LegalFooter';

export function SignInNotice({ title, children, notice }: { title: string; children: ReactNode; notice?: boolean }) {
  return <main className="ky-auth">
    <div className="ky-auth-body">
      <div className="stack" style={{ justifyItems: 'start' }}>
        <h1>{title}</h1>
        {children}
      </div>
    </div>
    <LegalFooter notice={notice} />
  </main>;
}

export function hostedSignInURL({ current, retry = false }: { current: URL; retry?: boolean }) {
  const back = current.pathname === '/login'
    ? (current.searchParams.get('return') ?? '/') + current.hash
    : current.pathname + current.search + current.hash;
  const query = new URLSearchParams({ web: '1', return: back });
  if (retry) query.set('retry', '1');
  return `/api/sso/kysignon/login?${query}`;
}

// startKeyring is the hosted sign-in: the browser's key goes by POST and the sign-in returns with the
// app's key in the address bar. A start that fails lands on the retry screen.
function startKeyring(url: string, issuer: string) {
  const query = new URL(url, location.origin).searchParams;
  void startSignIn(query.get('return') ?? '/', issuer, query.get('retry') === '1').catch(() => {
    location.replace(`/login?${new URLSearchParams({ return: query.get('return')?.split('#')[0] ?? '/', sso_failed: '1' })}`);
  });
}

export function HostedSignIn({ signedOut, issuer = '', begin = (url: string) => issuer ? startKeyring(url, issuer) : location.replace(url) }: {
  signedOut: boolean;
  issuer?: string;
  begin?: (url: string) => void;
}) {
  const current = new URL(location.href);
  const failed = current.pathname === '/login' && current.searchParams.get('sso_failed') === '1';
  const started = useRef(false);
  const destination = hostedSignInURL({ current });

  useEffect(() => {
    if (!failed && !signedOut && !started.current) {
      started.current = true;
      begin(destination);
    }
  }, [begin, destination, failed, signedOut]);

  if (!failed && !signedOut) return profile !== 'ky' ? <LoginLoader /> : <p role="status">Redirecting to {names.account}…</p>;
  return <SignInNotice title={signedOut ? 'Signed out' : 'Couldn’t sign in'}>
    {failed && <p role="alert">Single sign-on didn’t complete. Try again to open {names.drive}.</p>}
    <button type="button" onClick={() => begin(hostedSignInURL({ current, retry: true }))}>
      {signedOut ? 'Sign in again' : 'Try again'}
    </button>
  </SignInNotice>;
}
