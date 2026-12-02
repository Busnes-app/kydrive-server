import { useEffect, useRef, type ReactNode } from 'react';
import { names } from '../brand';

export function SignInNotice({ title, children }: { title: string; children: ReactNode }) {
  return <main className="ky-auth">
    <div className="ky-auth-body">
      <h1>{title}</h1>
      {children}
    </div>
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

export function HostedSignIn({ signedOut, begin = (url: string) => location.replace(url) }: {
  signedOut: boolean;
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

  if (!failed && !signedOut) return <p role="status">Redirecting to {names.account}…</p>;
  return <SignInNotice title={signedOut ? 'Signed out' : 'Couldn’t sign in'}>
    {failed && <p role="alert">Single sign-on didn’t complete. Try again to open {names.drive}.</p>}
    <button type="button" onClick={() => begin(hostedSignInURL({ current, retry: true }))}>
      {signedOut ? 'Sign in again' : 'Try again'}
    </button>
  </SignInNotice>;
}
