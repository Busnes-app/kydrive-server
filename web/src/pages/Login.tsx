import React, { useState } from 'react';
import { Key, LogIn } from 'lucide-react';
import { Alert } from '../components/Alert';
import { CaptchaWidget } from '../components/CaptchaWidget';
import { ThemeSwitcher } from '../components/ThemeSwitcher';
import { brandLine } from '../brand';

interface LoginProps {
  onSuccess: (user: unknown) => void;
  appName: string;
  /** The install is operated by busnes.app LLC (KY_OPERATED_BY_BUSNES). */
  operated?: boolean;
  sso?: boolean;
  domainRouting?: boolean;
}

type Step = { kind: 'email' } | { kind: 'sso'; email: string } | { kind: 'password' };

export const Login: React.FC<LoginProps> = ({ onSuccess, appName, operated = false, sso, domainRouting }) => {
  const [step, setStep] = useState<Step>({ kind: 'email' });
  const [email, setEmail] = useState('');
  const [username, setUsername] = useState<string>('');
  const [password, setPassword] = useState<string>('');
  const [captchaToken, setCaptchaToken] = useState<string>('');
  // A solution is single-use server-side: each attempt mounts a fresh puzzle.
  const [captchaRound, setCaptchaRound] = useState<number>(0);
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string>('');

  const chooseRoute = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);
    try {
      const address = email.trim();
      const resp = await fetch('/api/sso/route', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email: address }),
      });
      if (resp.status === 429) throw new Error('Too many sign-in attempts. Try again in a minute.');
      if (resp.status === 400) throw new Error('Enter a valid email address.');
      if (!resp.ok) throw new Error('Couldn’t check sign-in. Try again.');
      const data: unknown = await resp.json();
      if (!data || typeof data !== 'object' || !('sso' in data) || typeof data.sso !== 'boolean') {
        throw new Error('Couldn’t check sign-in. Try again.');
      }
      setStep(data.sso ? { kind: 'sso', email: address } : { kind: 'password' });
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Couldn’t check sign-in. Try again.');
    } finally {
      setLoading(false);
    }
  };

  const changeEmail = () => {
    setError('');
    setPassword('');
    setCaptchaToken('');
    setStep({ kind: 'email' });
  };

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);

    try {
      const resp = await fetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          username,
          password,
          captcha_token: captchaToken || undefined,
        }),
      });
      setCaptchaToken('');
      setCaptchaRound((n) => n + 1);

      const data = await resp.json();
      if (!resp.ok) {
        throw new Error(data.error || 'Login failed');
      }

      if (data.authenticated) {
        onSuccess(data.user);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Login failed');
    } finally {
      setLoading(false);
    }
  };

  return (
    <main className="ky-auth">
      <div className="ky-auth-theme"><ThemeSwitcher /></div>
      <div className="ky-auth-body">
        <div className="ky-auth-brand">
          <img className="brand-mark" src="/app-icon.png" width={56} height={56} alt="" />
          <h1>{appName}</h1>
          <p>Organization files and shared workspaces.</p>
        </div>
        <div className="ky-auth-card">
          {sso && domainRouting && step.kind === 'email' ? (
            <form key="email" onSubmit={chooseRoute}>
              {error && <Alert>{error}</Alert>}
              <div className="ky-auth-field">
                <label htmlFor="login-email">Email address</label>
                <input id="login-email" type="email" autoFocus autoComplete="email" autoCapitalize="none" spellCheck={false} maxLength={254} value={email} onChange={(e) => setEmail(e.target.value)} required />
              </div>
              <button type="submit" className="ky-auth-submit" disabled={loading}>{loading ? 'Checking…' : 'Continue'}</button>
            </form>
          ) : sso && step.kind === 'sso' ? (
            <>
              <p>This email domain uses single sign-on.</p>
              <a className="ky-auth-submit" referrerPolicy="no-referrer" href={`/api/sso/kysignon/login?${new URLSearchParams({ login_hint: step.email })}`}>
                <Key aria-hidden="true" />
                <span>Continue to single sign-on</span>
              </a>
              <button type="button" className="ky-auth-link" onClick={() => setStep({ kind: 'password' })}>Use a password instead</button>
              <button type="button" className="ky-auth-link" onClick={changeEmail}>Use a different email address</button>
            </>
          ) : (
            <form key="password" onSubmit={handleLogin}>
              {error && <Alert>{error}</Alert>}
              <div className="ky-auth-field">
                <label htmlFor="login-username">Username</label>
                <input id="login-username" type="text" autoFocus autoComplete="username" autoCapitalize="none" spellCheck={false} value={username} onChange={(e) => setUsername(e.target.value)} required />
              </div>
              <div className="ky-auth-field">
                <label htmlFor="login-password">Password</label>
                <input id="login-password" type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required />
              </div>
              <CaptchaWidget key={captchaRound} onToken={setCaptchaToken} />
              <button type="submit" className="ky-auth-submit" disabled={loading}>
                <LogIn aria-hidden="true" />
                <span>{loading ? 'Signing in…' : 'Sign in'}</span>
              </button>
              {sso && domainRouting && <button type="button" className="ky-auth-link" disabled={loading} onClick={changeEmail}>Use a different email address</button>}
              {sso && <>
                <hr className="ky-auth-divider" />
                <a href="/api/sso/kysignon/login" className="ky-auth-sso">
                  <Key aria-hidden="true" />
                  <span>Continue with single sign-on</span>
                </a>
              </>}
            </form>
          )}
        </div>
        <p className="ky-auth-legal">{brandLine(operated)}</p>
      </div>
    </main>
  );
};
